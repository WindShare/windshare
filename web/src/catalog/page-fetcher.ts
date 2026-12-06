import type { CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
import { CatalogState } from './catalog-state'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
import {
  CatalogPageSlotPool,
  PrimaryAdmissionPool,
  type PrimaryAdmissionPriority,
} from './page-pipeline'
import type { CatalogPageStore } from './page-store'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogObject,
  type CatalogPage,
  type CatalogPageRequest,
  type ShareDescriptor,
} from './records'

export { identityText, requireNonNegativePageIndex } from './catalog-state'

export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

const NEVER_ABORTED_SIGNAL = new AbortController().signal

export interface CatalogPageFetcherOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly now?: () => number
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
}

export interface AbortReleaseHandoff {
  release(): void
}

export interface HeldPageFetchOptions {
  readonly signal: AbortSignal | undefined
  readonly joinInflight: boolean
}

export interface InteractivePageFetchOptions {
  readonly signal: AbortSignal | undefined
  readonly joinInflight: boolean
  readonly explicitRetry: boolean
  readonly startEpoch: number
  readonly handoff?: AbortReleaseHandoff
}

export type InteractiveFetchResult =
  | { readonly kind: 'object'; readonly object: CatalogObject }
  | { readonly kind: 'cached'; readonly page: CatalogPage }
  | { readonly kind: 'invalidated' }

export type SpeculativeFetchResult =
  | { readonly kind: 'object'; readonly object: CatalogObject }
  | { readonly kind: 'skipped' }

interface WirePageFlight {
  readonly key: string
  readonly generationText: string | undefined
  readonly controller: AbortController
  readonly promise: Promise<CatalogObject>
  waiters: number
  settled: boolean
}

/**
 * Unified async page-fetch, per-(dir, page) in-flight deduplication, and
 * primary/speculative concurrency admission engine shared by `loadDirectory`,
 * `browsePage` / `BrowseSession`, and `scanDirectory`.
 *
 * Invariant: `#flights` ONLY tracks already-admitted wire-active fetches (never
 * requests still queued in `PrimaryAdmissionPool`), so slot-holding callers
 * (`loadDirectory` / `scanDirectory`) joining an active flight can never deadlock.
 */
export class CatalogPageFetcher {
  readonly state: CatalogState
  readonly pageSlots: CatalogPageSlotPool
  readonly maximumConcurrentLoads: number
  readonly #primaryBudget: PrimaryAdmissionPool
  readonly #operations: CatalogOperationClient
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  /** Joinable, non-aborted wire-active fetches keyed by `${directoryIdText}#${pageIndex}`. */
  readonly #flights = new Map<string, WirePageFlight>()
  /** All unsettled wire fetches, including detached aborted flights pending close cleanup. */
  readonly #pendingFlights = new Set<WirePageFlight>()
  #activeSpeculativeFetches = 0

  constructor(options: CatalogPageFetcherOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    this.state = new CatalogState({
      descriptor: options.descriptor,
      store: options.store,
      ...(options.now === undefined ? {} : { now: options.now }),
      ...(options.browseCacheLimits === undefined ? {} : { browseCacheLimits: options.browseCacheLimits }),
    })
    this.maximumConcurrentLoads = maximum
    this.#primaryBudget = new PrimaryAdmissionPool(maximum)
    this.pageSlots = new CatalogPageSlotPool(maximum)
    this.#operations = options.operations
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.state.requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  /** Reserves one primary directory-level concurrency unit, queuing fairly when full. */
  async acquirePrimaryBudget(
    priority: PrimaryAdmissionPriority,
    signal: AbortSignal,
  ): Promise<() => void> {
    this.state.requireOpen()
    signal.throwIfAborted()
    const release = await this.#primaryBudget.acquire(priority, signal)
    if (this.state.closed || signal.aborted) {
      release()
      signal.throwIfAborted()
      this.state.requireOpen()
    }
    return release
  }

  async failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  /**
   * Fetches page 0 for callers holding a primary directory budget (`loadDirectory`,
   * `scanDirectory`, `findEntry`), acquiring a primary page slot around the RPC
   * and unwrapping authenticated directory failures.
   */
  async fetchHeldFirstPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    options: HeldPageFetchOptions & { readonly reuseCached?: boolean },
  ): Promise<CatalogPage> {
    if (options.reuseCached) {
      const cached = this.state.peekUncommittedPage(directoryIdText, 0)
      if (cached !== undefined) return cached
    }
    const releaseFirstSlot = this.pageSlots.acquirePrimary()
    let first: CatalogObject
    try {
      first = await this.fetchHeldPage(
        directoryIdText,
        { directoryId, pageIndex: 0 },
        { signal: options.signal, joinInflight: options.joinInflight },
      )
    } finally {
      releaseFirstSlot()
    }
    options.signal?.throwIfAborted()
    if (first.kind === 'failure') {
      throw new DirectoryFailureError(first.failure)
    }
    return first.page
  }

  /**
   * Reuses a cached uncommitted continuation page or fetches/joins an active
   * wire flight for a caller already holding a bounded pipeline slot.
   */
  fetchHeldContinuationPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    generation: Uint8Array<ArrayBuffer>,
    pageIndex: number,
    options: HeldPageFetchOptions,
  ): Promise<CatalogObject> {
    if (options.joinInflight) {
      const cached = this.state.peekUncommittedPage(directoryIdText, pageIndex)
      if (cached !== undefined) {
        return Promise.resolve({ kind: 'page', page: cached })
      }
    }
    return this.fetchHeldPage(
      directoryIdText,
      { directoryId, generation, pageIndex },
      options,
    )
  }

  /**
   * Fetches or joins an active wire flight for callers that already hold their
   * concurrency budget and page slot (`loadDirectory` and `scanDirectory`).
   */
  fetchHeldPage(
    directoryIdText: string,
    request: CatalogPageRequest,
    options: HeldPageFetchOptions,
  ): Promise<CatalogObject> {
    this.state.requireOpen()
    options.signal?.throwIfAborted()
    const requestGenText = generationTextOf(request)
    if (options.joinInflight) {
      const existing = this.#activeFlight(directoryIdText, request.pageIndex, requestGenText)
      if (existing !== undefined) {
        return this.#awaitFlight(existing, options.signal)
      }
    }
    const flight = this.#launchWireFlight(directoryIdText, request, requestGenText, undefined)
    return this.#awaitFlight(flight, options.signal)
  }

  /**
   * Fetches or joins an active wire flight for interactive `browsePage`,
   * adopting matching active flights before queuing and re-checking epoch,
   * failure, and cache state after admission wakeup.
   */
  async fetchInteractivePage(
    directoryIdText: string,
    request: CatalogPageRequest,
    options: InteractivePageFetchOptions,
  ): Promise<InteractiveFetchResult> {
    this.state.requireOpen()
    options.signal?.throwIfAborted()
    const requestGenText = generationTextOf(request)
    if (options.joinInflight) {
      const existing = this.#activeFlight(directoryIdText, request.pageIndex, requestGenText)
      if (existing !== undefined) {
        const object = await this.#awaitFlight(existing, options.signal, options.handoff)
        return { kind: 'object', object }
      }
    }
    // No active flight matched; release any unrelated prior session handle before
    // queueing or dispatching the new RPC.
    options.handoff?.release()

    const releaseBudget = await this.acquirePrimaryBudget(
      'interactive',
      options.signal ?? NEVER_ABORTED_SIGNAL,
    )
    let budgetOwnedByFlight = false
    try {
      const preDispatch = this.#checkPostWakeupState(
        directoryIdText,
        request.pageIndex,
        requestGenText,
        options,
      )
      if (preDispatch.kind === 'invalidated' || preDispatch.kind === 'cached') {
        return preDispatch
      }
      if (preDispatch.kind === 'join') {
        releaseBudget()
        budgetOwnedByFlight = true
        const object = await this.#awaitFlight(preDispatch.flight, options.signal)
        return { kind: 'object', object }
      }
      const releaseSlot = this.pageSlots.acquirePrimary()
      budgetOwnedByFlight = true
      const releaseWireResources = makeOneShotRelease(() => {
        releaseSlot()
        releaseBudget()
      })
      const flight = this.#launchWireFlight(
        directoryIdText,
        request,
        requestGenText,
        releaseWireResources,
      )
      const object = await this.#awaitFlight(flight, options.signal)
      return { kind: 'object', object }
    } finally {
      if (!budgetOwnedByFlight) {
        releaseBudget()
      }
    }
  }

  /**
   * Joins an active wire flight or launches a non-blocking speculative fetch
   * for `BrowseSession` next-page prefetch, yielding immediately when busy.
   */
  async fetchSpeculativePage(
    directoryIdText: string,
    request: CatalogPageRequest,
    signal: AbortSignal | undefined,
  ): Promise<SpeculativeFetchResult> {
    if (this.state.closed || signal?.aborted) return { kind: 'skipped' }
    const requestGenText = generationTextOf(request)
    const existing = this.#activeFlight(directoryIdText, request.pageIndex, requestGenText)
    if (existing !== undefined) {
      const object = await this.#awaitFlight(existing, signal)
      return { kind: 'object', object }
    }
    const releaseSpeculative = this.#tryAcquireSpeculativeSlot()
    if (releaseSpeculative === undefined) {
      return { kind: 'skipped' }
    }
    const flight = this.#launchWireFlight(
      directoryIdText,
      request,
      requestGenText,
      releaseSpeculative,
    )
    const object = await this.#awaitFlight(flight, signal)
    return { kind: 'object', object }
  }

  beginClose(reason: unknown): boolean {
    if (!this.state.markClosed()) return false
    this.#progressListeners.clear()
    this.#primaryBudget.close(reason)
    return true
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    this.#flights.clear()
    const pending: Promise<unknown>[] = []
    for (const flight of this.#pendingFlights) {
      if (!flight.controller.signal.aborted) {
        flight.controller.abort(reason)
      }
      pending.push(flight.promise)
    }
    return pending
  }

  finishClose(pending: readonly Promise<unknown>[]): void {
    this.state.clearVolatileState()
    if (pending.length === 0) {
      this.state.store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary.
    // Keep storage alive until its eventual completion observes cancellation and
    // removes staged authority; closing the store first would make cleanup fail.
    Promise.allSettled(pending)
      .then(() => this.state.store.close())
      .catch(() => undefined)
  }

  #checkPostWakeupState(
    directoryIdText: string,
    pageIndex: number,
    requestGenText: string | undefined,
    options: InteractivePageFetchOptions,
  ):
    | { readonly kind: 'dispatch' }
    | { readonly kind: 'invalidated' }
    | { readonly kind: 'cached'; readonly page: CatalogPage }
    | { readonly kind: 'join'; readonly flight: WirePageFlight } {
    if (this.state.directoryEpoch(directoryIdText) !== options.startEpoch) {
      return { kind: 'invalidated' }
    }
    this.state.checkCachedFailure(directoryIdText, options.explicitRetry)
    const cached = this.state.peekPage(directoryIdText, pageIndex)
    if (cached !== undefined) {
      return { kind: 'cached', page: cached }
    }
    if (options.joinInflight) {
      const existing = this.#activeFlight(directoryIdText, pageIndex, requestGenText)
      if (existing !== undefined) {
        return { kind: 'join', flight: existing }
      }
    }
    return { kind: 'dispatch' }
  }

  #activeFlight(
    directoryIdText: string,
    pageIndex: number,
    generationText: string | undefined,
  ): WirePageFlight | undefined {
    const flight = this.#flights.get(flightKey(directoryIdText, pageIndex))
    if (flight === undefined || this.state.closed || flight.controller.signal.aborted) {
      return undefined
    }
    if (
      generationText !== undefined &&
      flight.generationText !== undefined &&
      flight.generationText !== generationText
    ) {
      return undefined
    }
    return flight
  }

  #launchWireFlight(
    directoryIdText: string,
    request: CatalogPageRequest,
    generationText: string | undefined,
    releaseWireResources: (() => void) | undefined,
  ): WirePageFlight {
    const key = flightKey(directoryIdText, request.pageIndex)
    const controller = new AbortController()
    const flight: WirePageFlight = {
      key,
      generationText,
      controller,
      promise: Promise.resolve() as unknown as Promise<CatalogObject>,
      waiters: 0,
      settled: false,
    }
    this.#pendingFlights.add(flight)
    const promise = this.#executeWireFetch(
      directoryIdText,
      request,
      releaseWireResources,
      controller.signal,
    ).finally(() => {
      flight.settled = true
      releaseWireResources?.()
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingFlights.delete(flight)
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight = Object.assign(flight, { promise })
    if (!this.state.closed && !controller.signal.aborted) {
      this.#flights.set(key, activeFlight)
    }
    return activeFlight
  }

  async #executeWireFetch(
    directoryIdText: string,
    request: CatalogPageRequest,
    releaseWireResources: (() => void) | undefined,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    try {
      let opened: CatalogObject
      try {
        opened = await this.#fetchAndDecodePage(request, signal)
      } finally {
        // Release network concurrency slots immediately once the RPC settles so
        // local validation and state updates never throttle sibling pipelines.
        releaseWireResources?.()
      }
      signal.throwIfAborted()
      if (opened.kind === 'failure' && request.pageIndex !== 0) {
        throw new CatalogProtocolViolation(
          new CatalogClientError('Unexpected directory failure on continuation page'),
        )
      }
      if (opened.kind === 'page') {
        this.state.checkSingleGeneration(opened.page)
      }
      return opened
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
        this.state.invalidateDirectory(directoryIdText)
        return await this.failProtocol(error.reason)
      }
      throw error
    }
  }

  async #fetchAndDecodePage(
    request: CatalogPageRequest,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    const payload = await this.#operations.fetchPage(
      request,
      signal,
      (progress) => this.#publishScanProgress(progress),
    )
    signal.throwIfAborted()
    if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog payload exceeded its spool admission'),
      )
    }
    try {
      const opened = await decodeCatalogPayload(payload, this.state.descriptor, request)
      signal.throwIfAborted()
      return opened
    } catch (error) {
      signal.throwIfAborted()
      if (error instanceof CborError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
  }

  #tryAcquireSpeculativeSlot(): (() => void) | undefined {
    if (
      this.state.closed ||
      this.#primaryBudget.hasWaiters ||
      this.#primaryBudget.active + this.#activeSpeculativeFetches >= this.maximumConcurrentLoads
    ) {
      return undefined
    }
    const releaseSlot = this.pageSlots.tryAcquireSpeculative()
    if (releaseSlot === undefined) return undefined
    this.#activeSpeculativeFetches += 1
    return makeOneShotRelease(() => {
      this.#activeSpeculativeFetches = Math.max(0, this.#activeSpeculativeFetches - 1)
      releaseSlot()
    })
  }

  #releaseFlightWaiter(flight: WirePageFlight): void {
    flight.waiters -= 1
    if (flight.waiters === 0) {
      this.#detachAndAbortFlight(flight)
    }
  }

  async #awaitFlight(
    flight: WirePageFlight,
    signal: AbortSignal | undefined,
    handoff?: AbortReleaseHandoff,
  ): Promise<CatalogObject> {
    if (signal?.aborted) {
      if (flight.waiters === 0) {
        this.#detachAndAbortFlight(flight)
      }
      signal.throwIfAborted()
    }
    flight.waiters += 1
    const release = makeOneShotRelease(() => this.#releaseFlightWaiter(flight))
    // Detach synchronously on abort so cancelling a superseded waiter drops its
    // reference count immediately before a retry or follow-up inspects #flights.
    signal?.addEventListener('abort', release, { once: true })
    // Release superseded session handles only AFTER this primary waiter is
    // registered: a matching flight stays alive (waiters 2 -> 1), while an
    // unrelated flight drops to 0 waiters and aborts immediately.
    handoff?.release()
    try {
      return await awaitWithAbort(flight.promise, signal)
    } finally {
      signal?.removeEventListener('abort', release)
      release()
    }
  }

  #detachAndAbortFlight(flight: WirePageFlight): void {
    // Detach immediately before aborting so a rapid follow-up request on the
    // same (directory, page) starts a clean RPC instead of inheriting AbortError.
    if (this.#flights.get(flight.key) === flight) {
      this.#flights.delete(flight.key)
    }
    if (!flight.settled && !flight.controller.signal.aborted) {
      flight.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
    }
  }

  #publishScanProgress(progress: CatalogScanProgress): void {
    for (const listener of this.#progressListeners) {
      try {
        listener(Object.freeze({
          directoryId: progress.directoryId.slice(),
          attemptId: progress.attemptId.slice(),
          discoveredEntries: progress.discoveredEntries,
        }))
      } catch {
        // Catalog ownership and operation cleanup are independent of observers.
      }
    }
  }
}

function generationTextOf(request: CatalogPageRequest): string | undefined {
  return request.generation === undefined ? undefined : encodeBase64Url(request.generation)
}

function flightKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}

function makeOneShotRelease(fn: () => void): () => void {
  let released = false
  return () => {
    if (released) return
    released = true
    fn()
  }
}
