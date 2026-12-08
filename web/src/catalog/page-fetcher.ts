import type { CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import { ProtocolViolationError } from '../protocol/error'
import { CatalogState, type CatalogSharedState } from './catalog-state'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolError,
  type CatalogOperationClient,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
import {
  rejectedPrecondition,
  runBoundedPagePipeline,
  WireFlightPool,
  type PipelineConsumeAction,
  type PipelineFetchMode,
  type WireSlotPriority,
} from './page-pipeline'
import { CatalogPageStoreError, type CatalogPageStore } from './page-store'
import {
  validateCatalogPageIntrinsic,
  type DirectoryPageChainValidator,
} from './page-validator'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogObject,
  type CatalogPage,
  type CatalogPageRequest,
  type DirectoryFailure,
  type ShareDescriptor,
} from './records'

export { identityText, requireNonNegativePageIndex, type CatalogSharedState } from './catalog-state'

export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

const NEVER_ABORTED_SIGNAL = new AbortController().signal

export interface CatalogPageFetcherOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly now?: () => number
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
  readonly maxObservedGenerations?: number
}

export interface SpeculativePageFetchOptions {
  readonly signal: AbortSignal | undefined
  readonly startEpoch: number
  readonly validator: DirectoryPageChainValidator
}

export interface InteractivePageFetchOptions extends SpeculativePageFetchOptions {
  readonly explicitRetry: boolean
}

export interface PrimaryFirstPageOptions {
  readonly signal: AbortSignal | undefined
  readonly beforeDispatch?: () => void
}

export interface ContinuationPipelineOptions {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly generation: Uint8Array<ArrayBuffer>
  readonly startPageIndex: number
  readonly pageCount: number
  readonly priority?: WireSlotPriority
  readonly signal: AbortSignal | undefined
  readonly shouldContinue?: () => boolean
  readonly onPage: (page: CatalogPage) => PipelineConsumeAction
}

export type InteractiveFetchResult =
  | { readonly kind: 'page'; readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator }
  | { readonly kind: 'failure'; readonly failure: DirectoryFailure }
  | { readonly kind: 'invalidated' }

export type SpeculativeFetchResult =
  | InteractiveFetchResult
  | { readonly kind: 'skipped' }

interface BrowsePublishPlan {
  readonly validator: DirectoryPageChainValidator
  readonly expectedEpoch: number
  readonly callerSignal: AbortSignal | undefined
  published: boolean
}

type SlotDispatchDecision<T> =
  | { readonly kind: 'done'; readonly value: T }
  | { readonly kind: 'join'; readonly promise: Promise<CatalogObject> }
  | { readonly kind: 'launch'; readonly launch: (releaseSlot: () => void) => Promise<CatalogObject> }

/**
 * Unified async page-fetch, per-(dir, page) in-flight deduplication, wire-slot
 * concurrency, continuation pipelining, and protocol-violation teardown engine
 * shared by `loadDirectory`, `BrowseSession`, `scanDirectoryUnordered`, and
 * `findEntry`.
 */
export class CatalogPageFetcher {
  readonly #state: CatalogState
  readonly state: CatalogSharedState
  readonly maximumConcurrentLoads: number
  readonly #wireFlights: WireFlightPool<CatalogObject>
  readonly #operations: CatalogOperationClient
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  #protocolFailurePromise: Promise<void> | undefined

  constructor(options: CatalogPageFetcherOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    const state = new CatalogState({
      descriptor: options.descriptor,
      store: options.store,
      ...(options.now === undefined ? {} : { now: options.now }),
      ...(options.browseCacheLimits === undefined ? {} : { browseCacheLimits: options.browseCacheLimits }),
      ...(options.maxObservedGenerations === undefined
        ? {}
        : { maxObservedGenerations: options.maxObservedGenerations }),
    })
    this.#state = state
    this.state = state
    this.maximumConcurrentLoads = maximum
    this.#wireFlights = new WireFlightPool<CatalogObject>(maximum)
    this.#operations = options.operations
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.#state.requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  /**
   * Executes an operation and funnels any remote protocol violation
   * (`ProtocolViolationError` or authenticated-ownership `CatalogPageStoreError`)
   * through share-wide browse invalidation and `failProtocol` in one shared place.
   */
  async runProtocolGuarded<T>(
    operation: () => Promise<T>,
    signal?: AbortSignal,
  ): Promise<T> {
    try {
      return await operation()
    } catch (error) {
      if (isCatalogProtocolViolation(error)) {
        return await this.failProtocol(error)
      }
      if (
        error instanceof CatalogClientError &&
        this.#state.protocolFailed &&
        !this.#state.closed &&
        this.#protocolFailurePromise !== undefined
      ) {
        // Callers failing closed via requireOpen() must still observe the single
        // async failProtocol teardown before rejecting unless explicitly aborted.
        await awaitWithAbort(this.#protocolFailurePromise, signal)
      }
      throw error
    }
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
    this.#state.requireOpen()
    options.signal?.throwIfAborted()
    const cached = this.#state.peekPage(directoryIdText, 0)
    if (cached !== undefined) {
      return { kind: 'page', page: cached }
    }

    const request: CatalogPageRequest = { directoryId, pageIndex: 0 }
    const key = flightKey(directoryIdText, 0)
    const joined = this.#wireFlights.joinActive(
      key,
      undefined,
      options.signal,
      options.beforeDispatch,
    )
    if (joined !== undefined) {
      return await joined
    }

    const releaseSlot = this.#wireFlights.tryAcquirePrimary()
      ?? await this.#wireFlights.acquire('primary', options.signal ?? NEVER_ABORTED_SIGNAL)
    const outcome = await this.#dispatchWithSlot<CatalogObject>(releaseSlot, () => {
      this.#state.requireOpen()
      options.signal?.throwIfAborted()
      const cachedAfterWait = this.#state.peekPage(directoryIdText, 0)
      if (cachedAfterWait !== undefined) {
        return { kind: 'done', value: { kind: 'page', page: cachedAfterWait } }
      }
      options.beforeDispatch?.()
      return this.#prepareWireDispatch(directoryIdText, key, request, undefined, options.signal)
    })
    return outcome.kind === 'done' ? outcome.value : outcome.object
  }

  /**
   * Streams continuation pages `startPageIndex..pageCount-1` through the
   * bounded sliding-window pipeline, enforcing that continuation responses are
   * pages (never `DirectoryFailure`) and delivering strictly ascending pages.
   */
  async pipelineContinuationPages(options: ContinuationPipelineOptions): Promise<void> {
    const signal = options.signal ?? NEVER_ABORTED_SIGNAL
    const headPriority = options.priority ?? 'primary'
    await runBoundedPagePipeline({
      pageCount: options.pageCount,
      startPageIndex: options.startPageIndex,
      windowSize: this.#wireFlights.speculativeLimit,
      subscribeWake: (listener) => this.#wireFlights.subscribeSpeculativeWake(listener),
      signal,
      ...(options.shouldContinue === undefined ? {} : { shouldContinue: options.shouldContinue }),
      startPage: (pageIndex, mode, workerSignal) =>
        this.#startPipelinePage(
          options.directoryId,
          options.directoryIdText,
          options.generation,
          pageIndex,
          mode,
          workerSignal,
          headPriority,
        ),
      consumePage: (_pageIndex, opened) => {
        signal.throwIfAborted()
        if (opened.kind !== 'page') {
          throw new CatalogProtocolError('Unexpected directory failure on continuation page')
        }
        return options.onPage(opened.page)
      },
    })
  }

  /**
   * Fetches or joins an active wire flight for interactive `browsePage`,
   * adopting matching active flights before queuing, re-checking epoch,
   * failure, cache, and active-flight state upon wire-slot wakeup, and
   * absorbing cached/joined/launched validation and publish paths internally.
   */
  async fetchInteractivePage(
    directoryIdText: string,
    request: CatalogPageRequest,
    options: InteractivePageFetchOptions,
  ): Promise<InteractiveFetchResult> {
    this.#state.requireOpen()
    options.signal?.throwIfAborted()
    const requestGenText = generationTextOf(request)
    const key = flightKey(directoryIdText, request.pageIndex)
    const joined = this.#wireFlights.joinActive(key, requestGenText, options.signal)
    if (joined !== undefined) {
      return this.#finalizeJoinedBrowseObject(directoryIdText, await joined, options)
    }

    const releaseSlot = this.#wireFlights.tryAcquirePrimary()
      ?? await this.#wireFlights.acquire('interactive', options.signal ?? NEVER_ABORTED_SIGNAL)
    const publishPlan = createBrowsePublishPlan(options.validator, options.startEpoch, options.signal)
    const outcome = await this.#dispatchWithSlot<CatalogPage | undefined>(releaseSlot, () => {
      this.#state.requireOpen()
      options.signal?.throwIfAborted()
      if (!this.#state.isDirectoryFresh(directoryIdText, options.startEpoch)) {
        return { kind: 'done', value: undefined }
      }
      this.#state.checkCachedFailure(directoryIdText, options.explicitRetry)
      const cached = this.#state.peekPage(directoryIdText, request.pageIndex)
      if (cached !== undefined) {
        return { kind: 'done', value: cached }
      }
      return this.#prepareWireDispatch(
        directoryIdText,
        key,
        request,
        requestGenText,
        options.signal,
        publishPlan,
      )
    })
    if (outcome.kind === 'done') {
      return outcome.value === undefined
        ? { kind: 'invalidated' }
        : this.#acceptAndPublishBrowsePage(directoryIdText, outcome.value, options)
    }
    return outcome.launched
      ? this.#finalizePublishedBrowseFetch(directoryIdText, outcome.object, publishPlan, options.signal)
      : this.#finalizeJoinedBrowseObject(directoryIdText, outcome.object, options)
  }

  /**
   * Joins an active wire flight or launches a non-blocking speculative fetch
   * for `BrowseSession` next-page prefetch, yielding immediately when busy.
   */
  async fetchSpeculativePage(
    directoryIdText: string,
    request: CatalogPageRequest,
    options: SpeculativePageFetchOptions,
  ): Promise<SpeculativeFetchResult> {
    if (this.#state.closed || this.#state.protocolFailed || options.signal?.aborted) {
      return { kind: 'skipped' }
    }
    if (!this.#state.isDirectoryFresh(directoryIdText, options.startEpoch)) {
      return { kind: 'invalidated' }
    }
    const requestGenText = generationTextOf(request)
    const key = flightKey(directoryIdText, request.pageIndex)
    const joined = this.#wireFlights.joinActive(key, requestGenText, options.signal)
    if (joined !== undefined) {
      return this.#finalizeJoinedBrowseObject(directoryIdText, await joined, options)
    }
    const releaseSlot = this.#wireFlights.tryAcquireSpeculative()
    if (releaseSlot === undefined) {
      return { kind: 'skipped' }
    }
    const publishPlan = createBrowsePublishPlan(options.validator, options.startEpoch, options.signal)
    const object = await this.#launchWireFlight(
      directoryIdText,
      key,
      request,
      requestGenText,
      releaseSlot,
      options.signal,
      publishPlan,
    )
    return this.#finalizePublishedBrowseFetch(directoryIdText, object, publishPlan, options.signal)
  }

  close(
    reason: unknown,
    abortExtra?: (closeReason: unknown) => readonly Promise<unknown>[],
  ): void {
    if (!this.#state.markClosed()) return
    this.#progressListeners.clear()
    this.#wireFlights.beginClose(reason)
    const extraPending = abortExtra?.(reason) ?? []
    const pending: Promise<unknown>[] = [
      ...extraPending,
      ...this.#wireFlights.abortAndCollectPending(reason),
    ]
    this.#state.closeStorage(pending)
  }

  #startPipelinePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    generation: Uint8Array<ArrayBuffer>,
    pageIndex: number,
    mode: PipelineFetchMode,
    signal: AbortSignal,
    headPriority: WireSlotPriority,
  ): Promise<CatalogObject> | undefined {
    if (this.#state.closed || this.#state.protocolFailed || signal.aborted) {
      if (mode === 'speculative') return undefined
      if (signal.aborted) return rejectedPrecondition(signal)
      try {
        this.#state.requireOpen()
      } catch (error) {
        return Promise.reject(error)
      }
    }
    const cached = this.#state.peekPage(directoryIdText, pageIndex)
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
    return this.#fetchQueuedPipelinePage(
      directoryIdText,
      key,
      request,
      requestGenText,
      headPriority,
      signal,
    )
  }

  async #fetchQueuedPipelinePage(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    requestGenText: string | undefined,
    headPriority: WireSlotPriority,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    const releaseSlot = await this.#wireFlights.acquire(headPriority, signal)
    const outcome = await this.#dispatchWithSlot<CatalogObject>(releaseSlot, () => {
      this.#state.requireOpen()
      signal.throwIfAborted()
      const cached = this.#state.peekPage(directoryIdText, request.pageIndex)
      if (cached !== undefined) {
        return { kind: 'done', value: { kind: 'page', page: cached } }
      }
      return this.#prepareWireDispatch(
        directoryIdText,
        key,
        request,
        requestGenText,
        signal,
      )
    })
    return outcome.kind === 'done' ? outcome.value : outcome.object
  }

  #prepareWireDispatch(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    generationText: string | undefined,
    signal: AbortSignal | undefined,
    publishPlan?: BrowsePublishPlan,
  ): Exclude<SlotDispatchDecision<never>, { readonly kind: 'done' }> {
    const existing = this.#wireFlights.joinActive(key, generationText, signal)
    if (existing !== undefined) {
      return { kind: 'join', promise: existing }
    }
    return {
      kind: 'launch',
      launch: (slot) => this.#launchWireFlight(
        directoryIdText,
        key,
        request,
        generationText,
        slot,
        signal,
        publishPlan,
      ),
    }
  }

  async #dispatchWithSlot<T>(
    releaseSlot: () => void,
    prepare: () => SlotDispatchDecision<T>,
  ): Promise<
    | { readonly kind: 'done'; readonly value: T }
    | { readonly kind: 'object'; readonly object: CatalogObject; readonly launched: boolean }
  > {
    let slotTransferred = false
    try {
      const decision = prepare()
      if (decision.kind === 'done') {
        return decision
      }
      if (decision.kind === 'join') {
        releaseSlot()
        slotTransferred = true
        return { kind: 'object', object: await decision.promise, launched: false }
      }
      slotTransferred = true
      return { kind: 'object', object: await decision.launch(releaseSlot), launched: true }
    } finally {
      if (!slotTransferred) {
        releaseSlot()
      }
    }
  }

  #acceptAndPublishBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
    options: SpeculativePageFetchOptions,
  ): InteractiveFetchResult | Promise<InteractiveFetchResult> {
    options.signal?.throwIfAborted()
    try {
      // Clone so cached, joined, and launched paths share identical validator
      // isolation and return the advanced chain state on success.
      const nextValidator = options.validator.clone()
      // Always validate authenticated responses and single-generation consistency
      // before checking epoch invalidation so protocol violations still failProtocol.
      this.#state.acceptValidatedPage(nextValidator, page)
      if (!this.#state.publishVerifiedBrowsePage(directoryIdText, page, {
        validator: nextValidator,
        expectedEpoch: options.startEpoch,
      })) {
        return { kind: 'invalidated' }
      }
      return { kind: 'page', page, validator: nextValidator }
    } catch (error) {
      if (isCatalogProtocolViolation(error)) {
        return this.failProtocol(error)
      }
      throw error
    }
  }

  #finalizeJoinedBrowseObject(
    directoryIdText: string,
    object: CatalogObject,
    options: SpeculativePageFetchOptions,
  ): InteractiveFetchResult | Promise<InteractiveFetchResult> {
    options.signal?.throwIfAborted()
    return object.kind === 'failure'
      ? { kind: 'failure', failure: object.failure }
      : this.#acceptAndPublishBrowsePage(directoryIdText, object.page, options)
  }

  #finalizePublishedBrowseFetch(
    directoryIdText: string,
    object: CatalogObject,
    publishPlan: BrowsePublishPlan,
    signal: AbortSignal | undefined,
  ): InteractiveFetchResult {
    signal?.throwIfAborted()
    if (object.kind === 'failure') {
      return { kind: 'failure', failure: object.failure }
    }
    if (!publishPlan.published || !this.#state.isDirectoryFresh(directoryIdText, publishPlan.expectedEpoch)) {
      return { kind: 'invalidated' }
    }
    return { kind: 'page', page: object.page, validator: publishPlan.validator }
  }

  #launchWireFlight(
    directoryIdText: string,
    key: string,
    request: CatalogPageRequest,
    generationText: string | undefined,
    releaseWireSlot: () => void,
    signal: AbortSignal | undefined,
    publishPlan?: BrowsePublishPlan,
  ): Promise<CatalogObject> {
    const flightEpoch = this.#state.directoryEpoch(directoryIdText)
    return this.#wireFlights.launchAndAwait(
      key,
      generationText,
      releaseWireSlot,
      signal,
      (flightSignal, detachAndReleaseSlot) =>
        this.#executeWireFetch(
          directoryIdText,
          request,
          flightEpoch,
          detachAndReleaseSlot,
          flightSignal,
          publishPlan,
        ),
    )
  }

  async #executeWireFetch(
    directoryIdText: string,
    request: CatalogPageRequest,
    flightEpoch: number,
    detachAndReleaseSlot: () => void,
    signal: AbortSignal,
    publishPlan?: BrowsePublishPlan,
  ): Promise<CatalogObject> {
    try {
      const opened = await this.#fetchAndDecodePage(request, signal)
      signal.throwIfAborted()
      if (opened.kind === 'failure') {
        if (request.pageIndex !== 0) {
          throw new CatalogProtocolError('Unexpected directory failure on continuation page')
        }
        // Persist a fresh page-0 directory failure before releasing the wire slot
        // so queued waiters observe failure-cache backoff without duplicating RPCs.
        this.#state.recordDirectoryFailure(directoryIdText, opened.failure, flightEpoch)
        return opened
      }
      this.#state.checkSingleGeneration(opened.page)
      validateCatalogPageIntrinsic(
        opened.page,
        this.#state.descriptor.syntheticRootId,
        true,
      )
      if (publishPlan !== undefined && !publishPlan.callerSignal?.aborted) {
        // Validate and publish interactive/prefetch pages before wire-slot release
        // so woken waiters and speculative pipeline listeners hit browseCache
        // instead of duplicating the RPC across the settlement boundary.
        // Skip publishing if the browse initiator aborted while a non-polluting
        // scan still shares the flight, preventing cross-caller cache pollution.
        this.#state.acceptValidatedPage(publishPlan.validator, opened.page)
        publishPlan.published = this.#state.publishVerifiedBrowsePage(
          directoryIdText,
          opened.page,
          {
            validator: publishPlan.validator,
            expectedEpoch: publishPlan.expectedEpoch,
          },
        )
      } else if (request.pageIndex === 0) {
        // Record generation and clear a superseded failure only after intrinsic
        // and single-generation checks pass so corrupt responses never erase
        // backoff and queued waiters observe cleared state upon wire-slot wakeup.
        this.#state.recordObservedGeneration(opened.page)
        this.#state.clearSupersededFailure(directoryIdText, flightEpoch)
      }
      return opened
    } catch (error) {
      // Cancellation takes precedence so a late decode fault on an aborted or
      // closed flight never fires failProtocol on a torn-down session.
      signal.throwIfAborted()
      if (isCatalogProtocolViolation(error)) {
        return await this.failProtocol(error, detachAndReleaseSlot)
      }
      throw error
    }
  }

  /**
   * Transitions the client into a terminal protocol-failed state, invalidates
   * all uncommitted browse state for the share, notifies the session to fail
   * terminally at most once per instance, and rejects with `CatalogClientError`.
   */
  async failProtocol(reason: unknown, beforeAsyncTeardown?: () => void): Promise<never> {
    this.#state.markProtocolFailed(reason)
    // Release any wire-flight table entry and slot only after terminal failure
    // and invalidation have run, so woken waiters fail closed instead of
    // observing stale browse state or joining a failing flight.
    beforeAsyncTeardown?.()
    let pending = this.#protocolFailurePromise
    if (pending === undefined) {
      let resolvePending!: () => void
      let rejectPending!: (error: unknown) => void
      pending = new Promise<void>((resolve, reject) => {
        resolvePending = resolve
        rejectPending = reject
      })
      // Prevent unhandled rejections if teardown fails while a caller aborts;
      // every caller still awaits the shared promise below.
      pending.catch(() => undefined)
      this.#protocolFailurePromise = pending
      try {
        Promise.resolve(this.#operations.failProtocol?.(reason))
          .then(resolvePending, rejectPending)
      } catch (error) {
        rejectPending(error)
      }
    }
    await pending
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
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
      throw new CatalogProtocolError('Catalog payload exceeded its spool admission')
    }
    const opened = await decodeCatalogPayload(payload, this.#state.descriptor, request)
    signal.throwIfAborted()
    return opened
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

function isCatalogProtocolViolation(error: unknown): boolean {
  return (
    error instanceof ProtocolViolationError ||
    (error instanceof CatalogPageStoreError && error.kind === 'authenticated-ownership')
  )
}

function createBrowsePublishPlan(
  validator: DirectoryPageChainValidator,
  expectedEpoch: number,
  callerSignal: AbortSignal | undefined,
): BrowsePublishPlan {
  return {
    validator: validator.clone(),
    expectedEpoch,
    callerSignal,
    published: false,
  }
}

function generationTextOf(request: CatalogPageRequest): string | undefined {
  return request.generation === undefined ? undefined : encodeBase64Url(request.generation)
}

function flightKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}
