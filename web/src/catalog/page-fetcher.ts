import type { CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import { ProtocolViolationError } from '../protocol/error'
import { CatalogState } from './catalog-state'
import {
  CatalogClientError,
  CatalogProtocolError,
  CatalogProtocolViolation,
  type CatalogOperationClient,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
import {
  type PipelineFetchMode,
  type WireSlotPriority,
} from './page-pipeline'
import type { CatalogPageStore } from './page-store'
import { DirectoryPageChainValidator } from './page-validator'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogObject,
  type CatalogPage,
  type CatalogPageRequest,
  type ShareDescriptor,
} from './records'
import {
  rejectedPrecondition,
  WireFlightPool,
  type WireFlight,
} from './wire-flights'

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

export interface InteractivePageFetchOptions {
  readonly signal: AbortSignal | undefined
  readonly explicitRetry: boolean
  readonly startEpoch: number
}

export interface PrimaryFirstPageOptions {
  readonly signal: AbortSignal | undefined
  readonly allowCommittedCache?: boolean
  readonly beforeDispatch?: () => void
}

export type InteractiveFetchResult =
  | { readonly kind: 'object'; readonly object: CatalogObject }
  | { readonly kind: 'cached'; readonly page: CatalogPage }
  | { readonly kind: 'invalidated' }

export type SpeculativeFetchResult =
  | { readonly kind: 'object'; readonly object: CatalogObject }
  | { readonly kind: 'skipped' }

/**
 * Unified async page-fetch, per-(dir, page) in-flight deduplication, and
 * wire-slot concurrency engine shared by `loadDirectory`, `BrowseSession`,
 * `scanDirectoryUnordered`, and `findEntry`.
 *
 * Invariants:
 * - Wire concurrency and active-flight deduplication live exclusively inside
 *   `#wireFlights`: every active wire flight owns one slot for the duration of
 *   its wire RPC and releases it internally on settlement, while cache hits and
 *   active flight joins consume 0 extra slots.
 */
export class CatalogPageFetcher {
  readonly state: CatalogState
  readonly maximumConcurrentLoads: number
  readonly #wireFlights: WireFlightPool<CatalogObject>
  readonly #operations: CatalogOperationClient
  readonly #progressListeners = new Set<CatalogScanProgressListener>()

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
    this.#wireFlights = new WireFlightPool<CatalogObject>(maximum)
    this.#operations = options.operations
  }

  get pipelineWindowSize(): number {
    return this.#wireFlights.speculativeLimit
  }

  subscribePipelineWake(listener: () => void): () => void {
    return this.#wireFlights.subscribeSpeculativeWake(listener)
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.state.requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  async failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  /**
   * Fetches page 0 for `loadDirectory` / streaming scans / `findEntry`, reusing
   * cached pages and active wire flights with 0 extra slots, and acquiring a
   * flight-owned primary wire slot only when dispatching a new RPC.
   */
  async fetchPrimaryFirstPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    options: PrimaryFirstPageOptions,
  ): Promise<CatalogObject> {
    this.state.requireOpen()
    options.signal?.throwIfAborted()
    const readCached = (): CatalogPage | undefined => (
      options.allowCommittedCache
        ? this.state.peekPage(directoryIdText, 0)
        : this.state.peekUncommittedPage(directoryIdText, 0)
    )
    const cached = readCached()
    if (cached !== undefined) {
      return { kind: 'page', page: cached }
    }

    const request: CatalogPageRequest = { directoryId, pageIndex: 0 }
    const key = flightKey(directoryIdText, 0)
    const joined = this.#wireFlights.joinActive(key, undefined, options.signal)
    if (joined !== undefined) {
      options.beforeDispatch?.()
      return await joined
    }

    const releaseSlot = this.#wireFlights.tryAcquirePrimary()
      ?? await this.#wireFlights.acquire('primary', options.signal ?? NEVER_ABORTED_SIGNAL)
    return this.#dispatchPrimaryFirstPage(
      directoryIdText,
      key,
      request,
      releaseSlot,
      readCached,
      options,
    )
  }

  /**
   * Starts a continuation page for `runBoundedPagePipeline`.
   * Cache hits and active wire-flight joins proceed with 0 extra slots.
   * New wire RPCs own their slot inside `WireFlightPool`: `'speculative'`
   * returns `undefined` when busy, while `'head'` acquires immediately when
   * free or waits fairly on `#wireFlights`.
   */
  startPipelinePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    generation: Uint8Array<ArrayBuffer>,
    pageIndex: number,
    mode: PipelineFetchMode,
    signal: AbortSignal,
    headPriority: WireSlotPriority = 'primary',
  ): Promise<CatalogObject> | undefined {
    if (this.state.closed || signal.aborted) {
      if (mode === 'speculative') return undefined
      return rejectedPrecondition(signal)
    }
    const cached = this.state.peekUncommittedPage(directoryIdText, pageIndex)
    if (cached !== undefined) {
      return Promise.resolve({ kind: 'page', page: cached })
    }
    const request: CatalogPageRequest = { directoryId, generation, pageIndex }
    const requestGenText = generationTextOf(request)
    const key = flightKey(directoryIdText, pageIndex)
    const joined = this.#wireFlights.joinActive(key, requestGenText, signal)
    if (joined !== undefined) {
      return joined
    }
    if (mode === 'speculative') {
      const releaseSlot = this.#wireFlights.tryAcquireSpeculative()
      if (releaseSlot === undefined) return undefined
      return this.#launchWireFlight(directoryIdText, key, request, requestGenText, releaseSlot, signal)
    }
    const immediateSlot = this.#wireFlights.tryAcquirePrimary()
    if (immediateSlot !== undefined) {
      return this.#launchWireFlight(directoryIdText, key, request, requestGenText, immediateSlot, signal)
    }
    return this.#fetchPrimaryPipelinePage(
      directoryIdText,
      key,
      request,
      requestGenText,
      headPriority,
      signal,
    )
  }

  /**
   * Fetches or joins an active wire flight for interactive `browsePage`,
   * adopting matching active flights before queuing and re-checking epoch,
   * failure, cache, and active-flight state upon wire-slot wakeup.
   */
  async fetchInteractivePage(
    directoryIdText: string,
    request: CatalogPageRequest,
    options: InteractivePageFetchOptions,
  ): Promise<InteractiveFetchResult> {
    this.state.requireOpen()
    options.signal?.throwIfAborted()
    const requestGenText = generationTextOf(request)
    const key = flightKey(directoryIdText, request.pageIndex)
    const joined = this.#wireFlights.joinActive(key, requestGenText, options.signal)
    if (joined !== undefined) {
      return { kind: 'object', object: await joined }
    }

    const releaseSlot = this.#wireFlights.tryAcquirePrimary()
      ?? await this.#wireFlights.acquire('interactive', options.signal ?? NEVER_ABORTED_SIGNAL)
    return this.#dispatchInteractiveAfterAdmission(
      directoryIdText,
      key,
      request,
      requestGenText,
      releaseSlot,
      options,
    )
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
    const key = flightKey(directoryIdText, request.pageIndex)
    const joined = this.#wireFlights.joinActive(key, requestGenText, signal)
    if (joined !== undefined) {
      return { kind: 'object', object: await joined }
    }
    const releaseSlot = this.#wireFlights.tryAcquireSpeculative()
    if (releaseSlot === undefined) {
      return { kind: 'skipped' }
    }
    const object = await this.#launchWireFlight(
      directoryIdText,
      key,
      request,
      requestGenText,
      releaseSlot,
      signal,
    )
    return { kind: 'object', object }
  }

  beginClose(reason: unknown): boolean {
    if (!this.state.markClosed()) return false
    this.#progressListeners.clear()
    this.#wireFlights.beginClose(reason)
    return true
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    return this.#wireFlights.abortAndCollectPending(reason)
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

  async #dispatchPrimaryFirstPage(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    releaseSlot: () => void,
    readCached: () => CatalogPage | undefined,
    options: PrimaryFirstPageOptions,
  ): Promise<CatalogObject> {
    let slotOwnedByFlight = false
    try {
      this.state.requireOpen()
      options.signal?.throwIfAborted()
      const cached = readCached()
      if (cached !== undefined) {
        return { kind: 'page', page: cached }
      }
      options.beforeDispatch?.()
      const joined = this.#wireFlights.joinActive(key, undefined, options.signal)
      if (joined !== undefined) {
        releaseSlot()
        slotOwnedByFlight = true
        return await joined
      }
      slotOwnedByFlight = true
      return await this.#launchWireFlight(
        directoryIdText,
        key,
        request,
        undefined,
        releaseSlot,
        options.signal,
      )
    } finally {
      if (!slotOwnedByFlight) {
        releaseSlot()
      }
    }
  }

  async #fetchPrimaryPipelinePage(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    requestGenText: string | undefined,
    headPriority: WireSlotPriority,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    const releaseSlot = await this.#wireFlights.acquire(headPriority, signal)
    let slotOwnedByFlight = false
    try {
      this.state.requireOpen()
      signal.throwIfAborted()
      const cached = this.state.peekUncommittedPage(directoryIdText, request.pageIndex)
      if (cached !== undefined) {
        return { kind: 'page', page: cached }
      }
      const joined = this.#wireFlights.joinActive(key, requestGenText, signal)
      if (joined !== undefined) {
        releaseSlot()
        slotOwnedByFlight = true
        return await joined
      }
      slotOwnedByFlight = true
      return await this.#launchWireFlight(
        directoryIdText,
        key,
        request,
        requestGenText,
        releaseSlot,
        signal,
      )
    } finally {
      if (!slotOwnedByFlight) {
        releaseSlot()
      }
    }
  }

  async #dispatchInteractiveAfterAdmission(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    requestGenText: string | undefined,
    releaseSlot: () => void,
    options: InteractivePageFetchOptions,
  ): Promise<InteractiveFetchResult> {
    let slotOwnedByFlight = false
    try {
      const preDispatch = this.#checkPostWakeupState(
        directoryIdText,
        key,
        request.pageIndex,
        requestGenText,
        options,
      )
      if (preDispatch.kind === 'invalidated' || preDispatch.kind === 'cached') {
        return preDispatch
      }
      if (preDispatch.kind === 'join') {
        releaseSlot()
        slotOwnedByFlight = true
        const object = await this.#wireFlights.awaitFlight(preDispatch.flight, options.signal)
        return { kind: 'object', object }
      }
      slotOwnedByFlight = true
      const object = await this.#launchWireFlight(
        directoryIdText,
        key,
        request,
        requestGenText,
        releaseSlot,
        options.signal,
      )
      return { kind: 'object', object }
    } finally {
      if (!slotOwnedByFlight) {
        releaseSlot()
      }
    }
  }

  #checkPostWakeupState(
    directoryIdText: string,
    key: string,
    pageIndex: number,
    requestGenText: string | undefined,
    options: InteractivePageFetchOptions,
  ):
    | { readonly kind: 'dispatch' }
    | { readonly kind: 'invalidated' }
    | { readonly kind: 'cached'; readonly page: CatalogPage }
    | { readonly kind: 'join'; readonly flight: WireFlight<CatalogObject> } {
    if (this.state.directoryEpoch(directoryIdText) !== options.startEpoch) {
      return { kind: 'invalidated' }
    }
    this.state.checkCachedFailure(directoryIdText, options.explicitRetry)
    const cached = this.state.peekPage(directoryIdText, pageIndex)
    if (cached !== undefined) {
      return { kind: 'cached', page: cached }
    }
    const existing = this.#wireFlights.activeFlight(key, requestGenText)
    if (existing !== undefined) {
      return { kind: 'join', flight: existing }
    }
    return { kind: 'dispatch' }
  }

  #launchWireFlight(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    generationText: string | undefined,
    releaseWireSlot: () => void,
    signal: AbortSignal | undefined,
  ): Promise<CatalogObject> {
    const flightEpoch = this.state.directoryEpoch(directoryIdText)
    return this.#wireFlights.launchAndAwait(
      key,
      generationText,
      releaseWireSlot,
      signal,
      (flightSignal, releaseSlot) =>
        this.#executeWireFetch(directoryIdText, request, flightEpoch, releaseSlot, flightSignal),
    )
  }

  async #executeWireFetch(
    directoryIdText: string,
    request: CatalogPageRequest,
    flightEpoch: number,
    releaseWireSlot: () => void,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    try {
      const opened = await this.#fetchAndDecodePage(request, signal)
      signal.throwIfAborted()
      if (opened.kind === 'failure') {
        if (request.pageIndex !== 0) {
          throw new CatalogProtocolViolation(
            new CatalogProtocolError('Unexpected directory failure on continuation page'),
          )
        }
        // Persist a fresh page-0 directory failure before releasing the wire slot
        // so queued waiters observe failure-cache backoff without duplicating RPCs.
        if (this.state.directoryEpoch(directoryIdText) === flightEpoch) {
          this.state.recordDirectoryFailure(directoryIdText, opened.failure)
        }
        return opened
      }
      this.state.checkSingleGeneration(opened.page)
      if (request.pageIndex === 0) {
        // Validate page-0 protocol invariants before clearing a superseded
        // failure so corrupt responses never erase backoff and queued waiters
        // observe the cleared failure state immediately upon wire-slot wakeup.
        const validator = new DirectoryPageChainValidator({
          syntheticRootId: this.state.descriptor.syntheticRootId,
          checkPageUniqueness: true,
        })
        this.state.acceptValidatedPage(validator, opened.page)
        if (this.state.directoryEpoch(directoryIdText) === flightEpoch) {
          this.state.clearSupersededFailure(directoryIdText)
        }
      }
      return opened
    } catch (error) {
      // Release the wire slot before any async protocol-failure teardown.
      releaseWireSlot()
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
        new CatalogProtocolError('Catalog payload exceeded its spool admission'),
      )
    }
    try {
      const opened = await decodeCatalogPayload(payload, this.state.descriptor, request)
      signal.throwIfAborted()
      return opened
    } catch (error) {
      signal.throwIfAborted()
      if (error instanceof ProtocolViolationError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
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
