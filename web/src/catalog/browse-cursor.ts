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
import type { CatalogClientRuntime } from './runtime'

interface BrowseStepFlight {
  readonly key: string
  readonly directoryIdText: string
  readonly epoch: number
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage>
  waiters: number
  settled: boolean
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'skip'; readonly validator: DirectoryPageChainValidator | undefined }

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
  ): Promise<CatalogPage> {
    const explicitRetry = options.explicitRetry ?? false
    const fastHit = this.#runtime.readCachedPage(directoryIdText, pageIndex)
    if (fastHit !== undefined) return fastHit
    this.#runtime.checkCachedFailure(directoryIdText, explicitRetry)

    const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
      signal: options.signal,
      speculative: false,
      explicitRetry,
    })
    if (result === undefined) {
      throw new CatalogClientError('Primary catalog browse page did not complete')
    }
    return result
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
      })
    } catch {
      // Speculative prefetch never surfaces transient failures to the active view;
      // authenticated protocol violations already invoke failProtocol before rejecting.
    }
  }

  #isFlightInvalidated(flight: BrowseStepFlight): boolean {
    return this.#runtime.closed || this.#runtime.directoryEpoch(flight.directoryIdText) !== flight.epoch
  }

  async #advanceToPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    let localValidator: DirectoryPageChainValidator | undefined
    let validatorEpoch = this.#runtime.directoryEpoch(directoryIdText)
    let checkState = false
    for (;;) {
      this.#runtime.requireOpen()
      options.signal?.throwIfAborted()
      if (checkState) {
        const recheck = this.#recheckBeforeStep(
          directoryIdText,
          targetPageIndex,
          localValidator,
          validatorEpoch,
          options.speculative,
        )
        if (recheck.done) return recheck.page
        localValidator = recheck.validator
        validatorEpoch = recheck.epoch
      }
      checkState = true

      // Join an active in-flight fetch for the exact target page immediately
      // (for example, adopting a speculative next-page prefetch on click).
      const targetFlight = this.#activeFlight(directoryIdText, targetPageIndex)
      if (targetFlight !== undefined) {
        return await this.#awaitFlight(targetFlight, options.signal)
      }

      const step = await this.#advanceOneStep(
        directoryId,
        directoryIdText,
        targetPageIndex,
        localValidator,
        options,
      )
      localValidator = step.validator
      const completion = this.#completeAdvanceStep(step, targetPageIndex)
      if (completion.done) return completion.page
    }
  }

  #recheckBeforeStep(
    directoryIdText: string,
    targetPageIndex: number,
    validator: DirectoryPageChainValidator | undefined,
    validatorEpoch: number,
    speculative: boolean,
  ):
    | { readonly done: true; readonly page: CatalogPage | undefined }
    | { readonly done: false; readonly validator: DirectoryPageChainValidator | undefined; readonly epoch: number } {
    const currentEpoch = this.#runtime.directoryEpoch(directoryIdText)
    const nextValidator = currentEpoch === validatorEpoch ? validator : undefined
    if (currentEpoch !== validatorEpoch && speculative) {
      return { done: true, page: undefined }
    }
    const fastHit = this.#runtime.readCachedPage(directoryIdText, targetPageIndex)
    if (fastHit !== undefined) return { done: true, page: fastHit }
    const cachedFailure = this.#runtime.store.loadFailure(directoryIdText)
    if (cachedFailure !== undefined) {
      if (speculative) return { done: true, page: undefined }
      this.#runtime.admitRetry(cachedFailure, false)
    }
    return { done: false, validator: nextValidator, epoch: currentEpoch }
  }

  #completeAdvanceStep(
    step: AdvanceStepResult,
    targetPageIndex: number,
  ): { readonly done: true; readonly page: CatalogPage | undefined } | { readonly done: false } {
    if (step.outcome === 'skip') return { done: true, page: undefined }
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
    localValidator: DirectoryPageChainValidator | undefined,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    const prepared = this.#prepareValidator(directoryIdText, targetPageIndex, localValidator)
    if (prepared.replayedTarget !== undefined) {
      return { outcome: 'page', page: prepared.replayedTarget, validator: prepared.validator }
    }
    const { validator } = prepared
    // Speculative prefetch only advances one immediate frontier page; it never
    // rewinds evicted earlier pages in the background.
    if (options.speculative && validator.nextPageIndex !== targetPageIndex) {
      return { outcome: 'skip', validator }
    }
    const stepFlight = this.#activeFlight(directoryIdText, validator.nextPageIndex)
    if (stepFlight !== undefined) {
      const page = await this.#awaitFlight(stepFlight, options.signal)
      // Drop localValidator when joining another flight so the next loop picks up
      // the winning flight's newly parked cursor instead of a stale local copy.
      return { outcome: 'page', page, validator: undefined }
    }
    const page = await this.#runStep(directoryId, directoryIdText, validator, options)
    if (page === undefined) return { outcome: 'skip', validator }
    return { outcome: 'page', page, validator }
  }

  #prepareValidator(
    directoryIdText: string,
    targetPageIndex: number,
    localValidator: DirectoryPageChainValidator | undefined,
  ): {
    readonly validator: DirectoryPageChainValidator
    readonly replayedTarget?: CatalogPage
  } {
    // Never retain an overshot validator across loop iterations; if a previously
    // cached target page was evicted concurrently, rewind cleanly from the cache.
    const reusableLocal = localValidator !== undefined && localValidator.nextPageIndex <= targetPageIndex
      ? localValidator
      : undefined
    const validator = reusableLocal ??
      this.#runtime.browseCache.getCursorFor(directoryIdText, targetPageIndex) ??
      new DirectoryPageChainValidator({
        syntheticRootId: this.#runtime.descriptor.syntheticRootId,
        checkPageUniqueness: true,
      })
    const replayedTarget = this.#replayCachedPrefix(directoryIdText, validator, targetPageIndex)
    if (replayedTarget !== undefined) {
      return { validator, replayedTarget }
    }
    if (validator.pageCount > 0 && targetPageIndex >= validator.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return { validator }
  }

  #replayCachedPrefix(
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    targetPageIndex: number,
  ): CatalogPage | undefined {
    while (validator.nextPageIndex <= targetPageIndex && !validator.terminal) {
      const page = this.#runtime.browseCache.getPage(directoryIdText, validator.nextPageIndex)
      if (page === undefined) return undefined
      if (validator.generationText !== '' && page.generationText !== validator.generationText) return undefined
      validator.accept(page)
      if (page.pageIndex === targetPageIndex) return page
    }
    return undefined
  }

  #activeFlight(directoryIdText: string, pageIndex: number): BrowseStepFlight | undefined {
    const flight = this.#flights.get(flightKey(directoryIdText, pageIndex))
    if (flight === undefined || this.#isFlightInvalidated(flight) || flight.controller.signal.aborted) {
      return undefined
    }
    return flight
  }

  async #runStep(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    const speculativeRelease = options.speculative ? this.#tryAcquireSpeculativeSlot() : undefined
    if (options.speculative && speculativeRelease === undefined) return undefined
    const pageIndex = validator.nextPageIndex
    const key = flightKey(directoryIdText, pageIndex)
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    const controller = new AbortController()
    const flight: BrowseStepFlight = {
      key,
      directoryIdText,
      epoch: this.#runtime.directoryEpoch(directoryIdText),
      controller,
      promise: Promise.resolve() as unknown as Promise<CatalogPage>,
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
    if (!this.#isFlightInvalidated(activeFlight)) {
      this.#flights.set(key, activeFlight)
    }
    return this.#awaitFlight(activeFlight, options.signal)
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
  ): Promise<CatalogPage> {
    try {
      const releaseSlot = speculativeRelease ?? await this.#runtime.acquirePrimaryPageFetch(signal)
      let opened: CatalogObject
      try {
        // Re-check local state after waking from the primary admission queue so
        // a directory committed or failed while queued avoids a wasted RPC.
        if (speculativeRelease === undefined) {
          const committed = this.#runtime.tryLoadCommittedPage(directoryIdText, request.pageIndex)
          if (committed !== undefined) return committed
          this.#runtime.checkCachedFailure(
            directoryIdText,
            this.#isFlightInvalidated(flight) ? false : explicitRetry,
          )
        }
        opened = await this.#runtime.fetchAndDecodePage(request, signal)
      } finally {
        // Release the network concurrency slot as soon as the RPC settles so
        // local state updates never throttle sibling pipelines or queued waiters.
        releaseSlot()
      }
      signal.throwIfAborted()
      const page = this.#unwrapOpenedPage(request, opened)
      validator.accept(page)
      this.#runtime.publishVerifiedBrowsePage(
        directoryIdText,
        () => !this.#isFlightInvalidated(flight),
        page,
        validator,
      )
      return page
    } catch (error) {
      return this.#handleStepError(directoryIdText, flight, error)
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
    error: unknown,
  ): Promise<never> {
    if (error instanceof CatalogPageValidationError) {
      this.#runtime.invalidateDirectory(directoryIdText)
      return await this.#runtime.failProtocol(new CatalogClientError(error.message, { cause: error }))
    }
    if (error instanceof CatalogProtocolViolation) {
      this.#runtime.invalidateDirectory(directoryIdText)
      return await this.#runtime.failProtocol(error.reason)
    }
    if (error instanceof DirectoryFailureError && !this.#isFlightInvalidated(flight)) {
      this.#runtime.recordDirectoryFailure(
        directoryIdText,
        error.failure,
        () => !this.#isFlightInvalidated(flight),
      )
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
  ): Promise<CatalogPage> {
    signal?.throwIfAborted()
    flight.waiters += 1
    let released = false
    const release = (): void => {
      if (released) return
      released = true
      this.#releaseFlightWaiter(flight)
    }
    // Detach synchronously on abort so cancelling a superseded waiter (such as
    // a speculative prefetch) immediately drops its reference count before the
    // caller invokes the next browsePage in the same turn.
    signal?.addEventListener('abort', release, { once: true })
    try {
      return await awaitWithAbort(flight.promise, signal)
    } finally {
      signal?.removeEventListener('abort', release)
      release()
    }
  }
}

function flightKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}
