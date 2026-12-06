import type { ParkedBrowseCursor } from './browse-cache'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import {
  CatalogPageValidationError,
  DirectoryPageChainValidator,
} from './page-validator'
import type {
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
} from './records'
import {
  type CatalogClientRuntime,
  identityText,
  requireNonNegativePageIndex,
} from './runtime'

export interface CatalogBrowseSession {
  /**
   * Loads `pageIndex` for interactive navigation, explicitly adopting this
   * session's in-flight prefetch when it matches the target page or its first
   * cursor step, cancelling unrelated work immediately, and scheduling
   * `pageIndex + 1` in the background once the page resolves.
   */
  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options?: CatalogRequestOptions,
  ): Promise<CatalogPage>
  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined
  cancel(reason?: unknown): void
}

/**
 * One-shot release handle carrying any superseded request/prefetch controllers
 * from a single `CatalogBrowseSession` into `CatalogBrowseCoordinator`.
 * Releasing only after a matching flight registers its new waiter keeps flight
 * adoption explicit and independent of pre-await synchronous execution timing.
 */
class BrowseSlotHandoff {
  #controllers: AbortController[]
  readonly #reason: unknown

  constructor(controllers: readonly (AbortController | undefined)[], reason: unknown) {
    this.#controllers = controllers.filter(
      (controller): controller is AbortController => controller !== undefined,
    )
    this.#reason = reason
  }

  release(): void {
    if (this.#controllers.length === 0) return
    const pending = this.#controllers
    this.#controllers = []
    for (const controller of pending) {
      controller.abort(this.#reason)
    }
  }
}

type BrowseFlightOutcome =
  | { readonly kind: 'page'; readonly page: CatalogPage }
  | { readonly kind: 'invalidated' }

interface BrowseStepFlight {
  readonly key: string
  readonly directoryIdText: string
  readonly epoch: number
  readonly generationText: string
  readonly originSeq: number
  readonly controller: AbortController
  readonly promise: Promise<BrowseFlightOutcome>
  waiters: number
  settled: boolean
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
  readonly handoff: BrowseSlotHandoff | undefined
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly cursor: ParkedBrowseCursor | undefined }
  | { readonly outcome: 'invalidated'; readonly cursor: undefined }
  | { readonly outcome: 'skip'; readonly cursor: ParkedBrowseCursor | undefined }

/**
 * Owns on-demand forward cursor fetches, per-(directory, page) flight
 * deduplication, and speculative next-page prefetch over `CatalogClientRuntime`.
 */
export class CatalogBrowseCoordinator {
  readonly #runtime: CatalogClientRuntime
  /** Joinable, non-aborted active flights keyed by `${directoryIdText}#${pageIndex}`. */
  readonly #flights = new Map<string, BrowseStepFlight>()
  /** All unsettled step flights, including aborted or invalidated flights detached from #flights. */
  readonly #pendingFlights = new Set<BrowseStepFlight>()
  #activeSpeculativeFetches = 0

  constructor(runtime: CatalogClientRuntime) {
    this.#runtime = runtime
  }

  createSession(): CatalogBrowseSession {
    return new InteractiveCatalogBrowseSession(this.#runtime, this)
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

  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: CatalogRequestOptions = {},
    handoff?: BrowseSlotHandoff,
  ): Promise<CatalogPage> {
    try {
      this.#runtime.requireOpen()
      options.signal?.throwIfAborted()
      const explicitRetry = options.explicitRetry ?? false
      if (explicitRetry) {
        // Explicit retry must never adopt a speculative prefetch or prior
        // waiter; detach them before inspecting cache or active flights.
        handoff?.release()
      }
      const fastHit = this.#runtime.readCachedPage(directoryIdText, pageIndex)
      if (fastHit !== undefined) {
        handoff?.release()
        return fastHit
      }
      this.#runtime.checkCachedFailure(directoryIdText, explicitRetry)

      const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
        signal: options.signal,
        speculative: false,
        explicitRetry,
        handoff,
      })
      if (result === undefined) {
        throw new CatalogClientError('Primary catalog browse page did not complete')
      }
      return result
    } finally {
      handoff?.release()
    }
  }

  async prefetchPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<void> {
    if (this.#runtime.closed || signal?.aborted) return
    try {
      const fastHit = this.#runtime.readCachedPage(directoryIdText, pageIndex)
      if (fastHit !== undefined) return
      if (this.#runtime.store.loadFailure(directoryIdText) !== undefined) return
      await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
        signal,
        speculative: true,
        explicitRetry: false,
        handoff: undefined,
      })
    } catch {
      // Speculative prefetch never surfaces transient failures to the active view;
      // authenticated protocol violations already invoke failProtocol before rejecting.
    }
  }

  #isFlightInvalidated(flight: BrowseStepFlight): boolean {
    return this.#runtime.closed || this.#runtime.directoryEpoch(flight.directoryIdText) !== flight.epoch
  }

  #isFlightStaleGeneration(flight: BrowseStepFlight): boolean {
    return this.#runtime.browseCache.isStaleGeneration(
      flight.directoryIdText, flight.generationText, flight.originSeq,
    )
  }

  async #advanceToPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    const releaseDirectory = this.#runtime.browseCache.retainDirectory(directoryIdText)
    try {
      let localCursor: ParkedBrowseCursor | undefined
      let validatorEpoch = this.#runtime.directoryEpoch(directoryIdText)
      let checkState = false
      for (;;) {
        this.#runtime.requireOpen()
        options.signal?.throwIfAborted()
        if (checkState) {
          const recheck = this.#recheckBeforeStep(
            directoryIdText,
            targetPageIndex,
            localCursor,
            validatorEpoch,
            options.speculative,
          )
          if (recheck.done) return recheck.page
          localCursor = recheck.cursor
          validatorEpoch = recheck.epoch
        }
        checkState = true

        // Join an active in-flight fetch for the exact target page immediately
        // (for example, adopting a speculative next-page prefetch on click).
        const targetFlight = this.#activeFlight(directoryIdText, targetPageIndex)
        if (targetFlight !== undefined) {
          const outcome = await this.#awaitFlight(targetFlight, options.signal, options.handoff)
          if (outcome.kind === 'page') return outcome.page
          localCursor = undefined
          continue
        }

        const step = await this.#advanceOneStep(
          directoryId,
          directoryIdText,
          targetPageIndex,
          localCursor,
          options,
        )
        localCursor = step.cursor
        const completion = this.#completeAdvanceStep(step, targetPageIndex)
        if (completion.done) return completion.page
      }
    } finally {
      releaseDirectory()
    }
  }

  #recheckBeforeStep(
    directoryIdText: string,
    targetPageIndex: number,
    cursor: ParkedBrowseCursor | undefined,
    validatorEpoch: number,
    speculative: boolean,
  ):
    | { readonly done: true; readonly page: CatalogPage | undefined }
    | { readonly done: false; readonly cursor: ParkedBrowseCursor | undefined; readonly epoch: number } {
    const currentEpoch = this.#runtime.directoryEpoch(directoryIdText)
    const generationSuperseded = cursor !== undefined && this.#runtime.browseCache.isStaleGeneration(
      directoryIdText, cursor.validator.generationText, cursor.originSeq,
    )
    const invalidated = currentEpoch !== validatorEpoch || generationSuperseded
    if (invalidated && speculative) return { done: true, page: undefined }
    const fastHit = this.#runtime.readCachedPage(directoryIdText, targetPageIndex)
    if (fastHit !== undefined) return { done: true, page: fastHit }
    const cachedFailure = this.#runtime.store.loadFailure(directoryIdText)
    if (cachedFailure !== undefined) {
      if (speculative) return { done: true, page: undefined }
      this.#runtime.admitRetry(cachedFailure, false)
    }
    return { done: false, cursor: invalidated ? undefined : cursor, epoch: currentEpoch }
  }

  #completeAdvanceStep(
    step: AdvanceStepResult,
    targetPageIndex: number,
  ): { readonly done: true; readonly page: CatalogPage | undefined } | { readonly done: false } {
    if (step.outcome === 'skip') return { done: true, page: undefined }
    if (step.outcome === 'invalidated') return { done: false }
    if (step.page.pageIndex === targetPageIndex) return { done: true, page: step.page }
    if (targetPageIndex >= step.page.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return { done: false }
  }

  async #advanceOneStep(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    localCursor: ParkedBrowseCursor | undefined,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    const prepared = this.#prepareValidator(directoryIdText, targetPageIndex, localCursor)
    const cursor = prepared.originSeq === undefined
      ? undefined
      : { validator: prepared.validator, originSeq: prepared.originSeq }
    if (prepared.replayedTarget !== undefined) {
      options.handoff?.release()
      return { outcome: 'page', page: prepared.replayedTarget, cursor }
    }
    const { validator, originSeq } = prepared
    // Speculative prefetch only advances one immediate frontier page; it never
    // rewinds evicted earlier pages in the background.
    if (options.speculative && validator.nextPageIndex !== targetPageIndex) {
      return { outcome: 'skip', cursor }
    }
    const stepFlight = this.#activeFlight(directoryIdText, validator.nextPageIndex)
    if (stepFlight !== undefined) {
      const outcome = await this.#awaitFlight(stepFlight, options.signal, options.handoff)
      if (outcome.kind === 'invalidated') {
        return { outcome: 'invalidated', cursor: undefined }
      }
      // Drop localCursor when joining another flight so the next loop picks up
      // the winning flight's newly parked cursor instead of a stale local copy.
      return { outcome: 'page', page: outcome.page, cursor: undefined }
    }
    return this.#runStep(directoryId, directoryIdText, validator, originSeq, options)
  }

  #prepareValidator(
    directoryIdText: string,
    targetPageIndex: number,
    localCursor: ParkedBrowseCursor | undefined,
  ): {
    readonly validator: DirectoryPageChainValidator
    readonly originSeq?: number
    readonly replayedTarget?: CatalogPage
  } {
    // Never retain an overshot cursor across loop iterations; if a previously
    // cached target page was evicted concurrently, rewind cleanly from the cache.
    const reusableLocal = localCursor !== undefined && localCursor.validator.nextPageIndex <= targetPageIndex
      ? localCursor
      : undefined
    const parked = reusableLocal ?? this.#runtime.browseCache.getCursorFor(directoryIdText, targetPageIndex)
    const validator = parked?.validator ?? new DirectoryPageChainValidator({
      syntheticRootId: this.#runtime.descriptor.syntheticRootId,
      checkPageUniqueness: true,
    })
    let originSeq = parked?.originSeq
    const replayed = this.#replayCachedPrefix(directoryIdText, validator, targetPageIndex)
    if (replayed.originSeq !== undefined && (originSeq === undefined || replayed.originSeq > originSeq)) {
      originSeq = replayed.originSeq
    }
    if (replayed.target !== undefined) {
      return { validator, ...(originSeq === undefined ? {} : { originSeq }), replayedTarget: replayed.target }
    }
    if (validator.pageCount > 0 && targetPageIndex >= validator.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return { validator, ...(originSeq === undefined ? {} : { originSeq }) }
  }

  #replayCachedPrefix(
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    targetPageIndex: number,
  ): { readonly target?: CatalogPage; readonly originSeq?: number } {
    let replayedOriginSeq: number | undefined
    while (validator.nextPageIndex <= targetPageIndex && !validator.terminal) {
      const hit = this.#runtime.browseCache.getPageWithOrigin(directoryIdText, validator.nextPageIndex)
      if (hit === undefined) break
      if (validator.generationText !== '' && hit.page.generationText !== validator.generationText) break
      validator.accept(hit.page)
      replayedOriginSeq = hit.originSeq
      if (hit.page.pageIndex === targetPageIndex) {
        return { target: hit.page, originSeq: replayedOriginSeq }
      }
    }
    return replayedOriginSeq === undefined ? {} : { originSeq: replayedOriginSeq }
  }

  #isFlightJoinable(flight: BrowseStepFlight): boolean {
    return !this.#isFlightInvalidated(flight) &&
      !flight.controller.signal.aborted &&
      !this.#isFlightStaleGeneration(flight)
  }

  #activeFlight(directoryIdText: string, pageIndex: number): BrowseStepFlight | undefined {
    const flight = this.#flights.get(flightKey(directoryIdText, pageIndex))
    return flight !== undefined && this.#isFlightJoinable(flight) ? flight : undefined
  }

  async #runStep(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    originSeq: number | undefined,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    const speculativeRelease = options.speculative ? this.#tryAcquireSpeculativeSlot() : undefined
    if (options.speculative && speculativeRelease === undefined) {
      return { outcome: 'skip', cursor: originSeq === undefined ? undefined : { validator, originSeq } }
    }
    if (!options.speculative) {
      // No active flight matched the target or first cursor step, so release any
      // unrelated prior session prefetch before dispatching the new RPC.
      options.handoff?.release()
    }
    const pageIndex = validator.nextPageIndex
    // Allocate a fresh observation sequence only when launching a live page-0
    // RPC; continuations inherit their parked or replayed generation originSeq.
    const flightOriginSeq = originSeq ?? this.#runtime.browseCache.nextOriginSeq()
    const key = flightKey(directoryIdText, pageIndex)
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    const controller = new AbortController()
    const flight: BrowseStepFlight = {
      key,
      directoryIdText,
      epoch: this.#runtime.directoryEpoch(directoryIdText),
      generationText: validator.generationText,
      originSeq: flightOriginSeq,
      controller,
      promise: Promise.resolve() as unknown as Promise<BrowseFlightOutcome>,
      waiters: 0,
      settled: false,
    }
    this.#pendingFlights.add(flight)
    const promise = this.#executeStep(
      directoryIdText,
      flight,
      request,
      validator,
      speculativeRelease,
      options.explicitRetry,
      controller.signal,
    ).finally(() => {
      flight.settled = true
      speculativeRelease?.()
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingFlights.delete(flight)
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight: BrowseStepFlight = Object.assign(flight, { promise })
    if (this.#isFlightJoinable(activeFlight)) {
      this.#flights.set(key, activeFlight)
    }
    const outcome = await this.#awaitFlight(activeFlight, options.signal)
    if (outcome.kind === 'invalidated') {
      return { outcome: 'invalidated', cursor: undefined }
    }
    return { outcome: 'page', page: outcome.page, cursor: { validator, originSeq: flightOriginSeq } }
  }

  #tryAcquireSpeculativeSlot(): (() => void) | undefined {
    const release = this.#runtime.tryAcquireSpeculativePageFetch(this.#activeSpeculativeFetches)
    if (release === undefined) return undefined
    this.#activeSpeculativeFetches += 1
    let released = false
    return () => {
      if (released) return
      released = true
      this.#activeSpeculativeFetches = Math.max(0, this.#activeSpeculativeFetches - 1)
      release()
    }
  }

  async #executeStep(
    directoryIdText: string,
    flight: BrowseStepFlight,
    request: CatalogPageRequest,
    validator: DirectoryPageChainValidator,
    speculativeRelease: (() => void) | undefined,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<BrowseFlightOutcome> {
    try {
      const releaseSlot = speculativeRelease ?? await this.#runtime.acquirePrimaryPageFetch(signal)
      let opened: CatalogObject
      try {
        // Re-check epoch invalidation and local state after waking from the primary
        // admission queue so a directory committed, failed, or superseded while
        // queued never issues a wasted or stale-generation RPC.
        if (speculativeRelease === undefined) {
          if (this.#isFlightInvalidated(flight) || this.#isFlightStaleGeneration(flight)) {
            return { kind: 'invalidated' }
          }
          const committed = this.#runtime.tryLoadCommittedPage(directoryIdText, request.pageIndex)
          if (committed !== undefined) {
            return { kind: 'page', page: committed }
          }
          this.#runtime.checkCachedFailure(directoryIdText, explicitRetry)
        }
        opened = await this.#runtime.fetchAndDecodePage(request, signal)
      } finally {
        // Release the network concurrency slot as soon as the RPC settles so
        // local state updates never throttle sibling pipelines or queued waiters.
        releaseSlot()
      }
      signal.throwIfAborted()
      const page = this.#unwrapOpenedPage(request, opened)
      // Always validate authenticated responses before discarding an invalidated
      // flight so protocol violations on superseded fetches still invoke failProtocol.
      validator.accept(page)
      if (this.#isFlightInvalidated(flight)) {
        return { kind: 'invalidated' }
      }
      this.#runtime.publishVerifiedBrowsePage(directoryIdText, page, validator, flight.originSeq)
      return { kind: 'page', page }
    } catch (error) {
      return this.#handleStepError(directoryIdText, flight, signal, error)
    }
  }

  #unwrapOpenedPage(request: CatalogPageRequest, opened: CatalogObject): CatalogPage {
    if (opened.kind === 'page') return opened.page
    if (request.pageIndex !== 0) {
      throw new CatalogPageValidationError('Unexpected directory failure on continuation page')
    }
    throw new DirectoryFailureError(opened.failure)
  }

  async #handleStepError(
    directoryIdText: string,
    flight: BrowseStepFlight,
    signal: AbortSignal,
    error: unknown,
  ): Promise<BrowseFlightOutcome> {
    if (error instanceof CatalogPageValidationError) {
      this.#runtime.invalidateDirectory(directoryIdText)
      return await this.#runtime.failProtocol(new CatalogClientError(error.message, { cause: error }))
    }
    if (error instanceof CatalogProtocolViolation) {
      this.#runtime.invalidateDirectory(directoryIdText)
      return await this.#runtime.failProtocol(error.reason)
    }
    if (error instanceof DirectoryFailureError) {
      if (!this.#isFlightInvalidated(flight)) {
        this.#runtime.recordDirectoryFailure(directoryIdText, error.failure)
      } else if (!this.#runtime.closed && !signal.aborted) {
        return { kind: 'invalidated' }
      }
    }
    throw error
  }

  #releaseFlightWaiter(flight: BrowseStepFlight): void {
    flight.waiters -= 1
    if (flight.waiters === 0) {
      // Detach immediately before aborting so a rapid follow-up request on the
      // same (directory, page) starts a clean RPC instead of inheriting this AbortError.
      if (this.#flights.get(flight.key) === flight) {
        this.#flights.delete(flight.key)
      }
      if (!flight.settled && !flight.controller.signal.aborted) {
        flight.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
      }
    }
  }

  async #awaitFlight(
    flight: BrowseStepFlight,
    signal: AbortSignal | undefined,
    handoff?: BrowseSlotHandoff,
  ): Promise<BrowseFlightOutcome> {
    signal?.throwIfAborted()
    flight.waiters += 1
    let released = false
    const release = (): void => {
      if (released) return
      released = true
      this.#releaseFlightWaiter(flight)
    }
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
}

class InteractiveCatalogBrowseSession implements CatalogBrowseSession {
  readonly #runtime: CatalogClientRuntime
  readonly #coordinator: CatalogBrowseCoordinator
  #activeRequest: AbortController | undefined
  #prefetchController: AbortController | undefined
  #generation = 0

  constructor(runtime: CatalogClientRuntime, coordinator: CatalogBrowseCoordinator) {
    this.#runtime = runtime
    this.#coordinator = coordinator
  }

  async browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    const cancelReason = new DOMException('A newer browse request replaced this one', 'AbortError')
    const generation = ++this.#generation
    const handoff = new BrowseSlotHandoff(
      [this.#takeRequest(), this.#takePrefetch()],
      cancelReason,
    )
    const requestController = new AbortController()
    const unlinkCallerSignal = linkAbortSignal(options.signal, requestController)
    this.#activeRequest = requestController
    try {
      this.#runtime.requireOpen()
      requestController.signal.throwIfAborted()
      const directoryIdText = identityText(directoryId, 'directory ID')
      requireNonNegativePageIndex(pageIndex)
      const directoryCopy = directoryId.slice()
      const page = await this.#coordinator.browsePage(
        directoryCopy,
        directoryIdText,
        pageIndex,
        {
          signal: requestController.signal,
          ...(options.explicitRetry ? { explicitRetry: true } : {}),
        },
        handoff,
      )
      if (
        generation === this.#generation &&
        !this.#runtime.closed &&
        !requestController.signal.aborted &&
        page.pageIndex + 1 < page.pageCount
      ) {
        this.#schedulePrefetch(directoryCopy, directoryIdText, page.pageIndex + 1)
      }
      return page
    } finally {
      handoff.release()
      unlinkCallerSignal()
      if (this.#activeRequest === requestController) {
        this.#activeRequest = undefined
      }
    }
  }

  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined {
    if (this.#runtime.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#runtime.peekCachedPage(directoryIdText, pageIndex)
  }

  cancel(reason: unknown = new DOMException('Browse session cancelled', 'AbortError')): void {
    this.#generation += 1
    this.#takeRequest()?.abort(reason)
    this.#takePrefetch()?.abort(reason)
  }

  #takeRequest(): AbortController | undefined {
    const active = this.#activeRequest
    this.#activeRequest = undefined
    return active
  }

  #takePrefetch(): AbortController | undefined {
    const active = this.#prefetchController
    this.#prefetchController = undefined
    return active
  }

  #schedulePrefetch(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
  ): void {
    if (this.#runtime.peekCachedPage(directoryIdText, pageIndex) !== undefined) {
      return
    }
    this.#takePrefetch()?.abort(new DOMException('Superseded by newer page prefetch', 'AbortError'))
    const controller = new AbortController()
    this.#prefetchController = controller
    this.#coordinator.prefetchPage(directoryId, directoryIdText, pageIndex, controller.signal)
      .catch(() => undefined)
      .finally(() => {
        if (this.#prefetchController === controller) {
          this.#prefetchController = undefined
        }
      })
  }
}

function linkAbortSignal(
  source: AbortSignal | undefined,
  target: AbortController,
): () => void {
  if (source === undefined) return () => undefined
  if (source.aborted) {
    target.abort(source.reason ?? new DOMException('Operation aborted', 'AbortError'))
    return () => undefined
  }
  const onAbort = () => {
    target.abort(source.reason ?? new DOMException('Operation aborted', 'AbortError'))
  }
  source.addEventListener('abort', onAbort, { once: true })
  return () => source.removeEventListener('abort', onAbort)
}

function flightKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}
