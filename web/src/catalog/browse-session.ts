import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import {
  type CatalogPageFetcher,
  identityText,
  requireNonNegativePageIndex,
} from './page-fetcher'
import { runBoundedPagePipeline } from './page-pipeline'
import { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
} from './records'

export interface CatalogBrowseSession {
  /**
   * Loads `pageIndex` for interactive navigation, adopting this session's
   * in-flight prefetch when it covers `(directoryId, pageIndex)` or an earlier
   * page on the same directory's forward chain, cancelling superseded session
   * work immediately, and scheduling `pageIndex + 1` in the background once
   * the page resolves.
   */
  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options?: CatalogRequestOptions,
  ): Promise<CatalogPage>
  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined
  cancel(reason?: unknown): void
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly cursor: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'invalidated'; readonly cursor: undefined }
  | { readonly outcome: 'skip'; readonly cursor: DirectoryPageChainValidator | undefined }

interface SessionPrefetchSlot {
  readonly directoryIdText: string
  readonly pageIndex: number
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage | undefined>
}

const PIPELINE_INVALIDATED_REASON = new DOMException('Catalog browse pipeline invalidated', 'AbortError')

/**
 * On-demand forward cursor walker and interactive browse session factory built
 * directly on top of `CatalogPageFetcher`'s unified per-(dir, page) wire flights.
 */
export class CatalogBrowseCoordinator {
  readonly #fetcher: CatalogPageFetcher

  constructor(fetcher: CatalogPageFetcher) {
    this.#fetcher = fetcher
  }

  createSession(): CatalogBrowseSession {
    return new InteractiveCatalogBrowseSession(this.#fetcher, this)
  }

  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const explicitRetry = options.explicitRetry ?? false
    const fastHit = this.#fetcher.state.readCachedPage(directoryIdText, pageIndex)
    if (fastHit !== undefined) {
      return fastHit
    }
    this.#fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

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
  ): Promise<CatalogPage | undefined> {
    if (this.#fetcher.state.closed || signal?.aborted) return undefined
    const fastHit = this.#fetcher.state.readCachedPage(directoryIdText, pageIndex)
    if (fastHit !== undefined) return fastHit
    if (this.#fetcher.state.store.loadFailure(directoryIdText) !== undefined) return undefined
    return this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
      signal,
      speculative: true,
      explicitRetry: false,
    })
  }

  async #advanceToPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    let localCursor: DirectoryPageChainValidator | undefined
    let validatorEpoch = this.#fetcher.state.directoryEpoch(directoryIdText)
    let checkState = false
    for (;;) {
      this.#fetcher.state.requireOpen()
      options.signal?.throwIfAborted()
      if (checkState) {
        const recheck = this.#recheckBeforeStep(
          directoryIdText, targetPageIndex, localCursor, validatorEpoch, options,
        )
        if (recheck.done) return recheck.page
        localCursor = recheck.cursor
        validatorEpoch = recheck.epoch
      }
      checkState = true

      const step = await this.#advanceOneStep(
        directoryId, directoryIdText, targetPageIndex, localCursor, validatorEpoch, options,
      )
      localCursor = step.cursor
      const completion = this.#completeAdvanceStep(step, targetPageIndex)
      if (completion.done) return completion.page
    }
  }

  #recheckBeforeStep(
    directoryIdText: string,
    targetPageIndex: number,
    cursor: DirectoryPageChainValidator | undefined,
    validatorEpoch: number,
    options: AdvanceStepOptions,
  ):
    | { readonly done: true; readonly page: CatalogPage | undefined }
    | { readonly done: false; readonly cursor: DirectoryPageChainValidator | undefined; readonly epoch: number } {
    const currentEpoch = this.#fetcher.state.directoryEpoch(directoryIdText)
    const invalidated = currentEpoch !== validatorEpoch
    if (invalidated && options.speculative) return { done: true, page: undefined }
    const fastHit = this.#fetcher.state.readCachedPage(directoryIdText, targetPageIndex)
    if (fastHit !== undefined) return { done: true, page: fastHit }
    const cachedFailure = this.#fetcher.state.store.loadFailure(directoryIdText)
    if (cachedFailure !== undefined) {
      if (options.speculative) return { done: true, page: undefined }
      this.#fetcher.state.admitRetry(cachedFailure, options.explicitRetry)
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
    localCursor: DirectoryPageChainValidator | undefined,
    startEpoch: number,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    const { validator, replayedTarget } = this.#prepareValidator(directoryIdText, targetPageIndex, localCursor)
    if (replayedTarget !== undefined) {
      return { outcome: 'page', page: replayedTarget, cursor: validator }
    }
    // Speculative prefetch only advances one immediate frontier page; it never
    // rewinds evicted earlier pages in the background.
    if (options.speculative && validator.nextPageIndex !== targetPageIndex) {
      return { outcome: 'skip', cursor: validator }
    }
    const pageIndex = validator.nextPageIndex
    // Once page 0 establishes generation and pageCount, multi-page advances or
    // rewinds (>= 2 remaining pages) reuse the bounded sliding-window pipeline
    // instead of serial 1-page-per-RTT fetches.
    if (!options.speculative && pageIndex > 0 && pageIndex < targetPageIndex) {
      return this.#pipelineAdvanceToPage(
        directoryId, directoryIdText, targetPageIndex, validator, startEpoch, options.signal,
      )
    }
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    return this.#fetchAndAcceptStep(directoryIdText, request, validator, startEpoch, options)
  }

  async #pipelineAdvanceToPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
    signal: AbortSignal | undefined,
  ): Promise<AdvanceStepResult> {
    const generation = validator.generation!.slice()
    const pipelineAbort = new AbortController()
    const unlinkCaller = forwardAbort(signal, pipelineAbort)
    let invalidated = false
    let targetPage: CatalogPage | undefined
    const abortInvalidated = (): void => {
      invalidated = true
      if (!pipelineAbort.signal.aborted) pipelineAbort.abort(PIPELINE_INVALIDATED_REASON)
    }
    try {
      await runBoundedPagePipeline({
        pageCount: targetPageIndex + 1,
        startPageIndex: validator.nextPageIndex,
        windowSize: this.#fetcher.pipelineWindowSize,
        subscribeWake: (listener) => this.#fetcher.subscribePipelineWake(listener),
        signal: pipelineAbort.signal,
        startPage: (pageIndex, mode, workerSignal) => {
          if (this.#isInvalidated(directoryIdText, startEpoch)) {
            abortInvalidated()
            return undefined
          }
          return this.#fetcher.startPipelinePage(
            directoryId, directoryIdText, generation, pageIndex, mode, workerSignal, 'interactive',
          )
        },
        consumePage: (_pageIndex, opened) => {
          if (invalidated) return
          signal?.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(new CatalogProtocolError('Unexpected directory failure on continuation page'))
          }
          // Always validate authenticated responses and single-generation consistency before
          // checking epoch invalidation so protocol violations still trigger failProtocol.
          this.#fetcher.state.acceptValidatedPage(validator, opened.page)
          if (this.#isInvalidated(directoryIdText, startEpoch)) {
            abortInvalidated()
            return
          }
          this.#fetcher.state.publishVerifiedBrowsePage(directoryIdText, opened.page, validator)
          if (opened.page.pageIndex === targetPageIndex) targetPage = opened.page
        },
      })
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
        this.#fetcher.state.invalidateDirectory(directoryIdText)
        return await this.#fetcher.failProtocol(error.reason)
      }
      if (invalidated && !signal?.aborted) return { outcome: 'invalidated', cursor: undefined }
      throw error
    } finally {
      unlinkCaller()
    }
    return invalidated || targetPage === undefined
      ? { outcome: 'invalidated', cursor: undefined }
      : { outcome: 'page', page: targetPage, cursor: validator }
  }

  async #fetchAndAcceptStep(
    directoryIdText: string,
    request: CatalogPageRequest,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    let opened: CatalogObject
    let finish: () => void
    if (options.speculative) {
      const result = await this.#fetcher.fetchSpeculativePage(directoryIdText, request, options.signal)
      if (result.kind === 'skipped') return { outcome: 'skip', cursor: validator }
      opened = result.object
      finish = result.finish
    } else {
      const result = await this.#fetcher.fetchInteractivePage(directoryIdText, request, {
        signal: options.signal,
        explicitRetry: options.explicitRetry,
        startEpoch,
      })
      if (result.kind === 'invalidated') return { outcome: 'invalidated', cursor: undefined }
      if (result.kind === 'cached') {
        return this.#acceptStepPage(directoryIdText, result.page, validator, startEpoch)
      }
      opened = result.object
      finish = result.finish
    }
    try {
      options.signal?.throwIfAborted()
      if (opened.kind === 'failure') {
        return this.#handleStepFailure(directoryIdText, opened.failure, startEpoch, options.signal)
      }
      return await this.#acceptStepPage(directoryIdText, opened.page, validator, startEpoch, finish)
    } finally {
      finish()
    }
  }

  async #acceptStepPage(
    directoryIdText: string,
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
    releaseBeforeFailProtocol?: () => void,
  ): Promise<AdvanceStepResult> {
    // Always validate authenticated responses and single-generation consistency
    // before checking epoch invalidation so protocol violations still failProtocol.
    try {
      this.#fetcher.state.acceptValidatedPage(validator, page)
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
        releaseBeforeFailProtocol?.()
        this.#fetcher.state.invalidateDirectory(directoryIdText)
        return await this.#fetcher.failProtocol(error.reason)
      }
      throw error
    }
    if (this.#isInvalidated(directoryIdText, startEpoch)) {
      return { outcome: 'invalidated', cursor: undefined }
    }
    this.#fetcher.state.publishVerifiedBrowsePage(directoryIdText, page, validator)
    return { outcome: 'page', page, cursor: validator }
  }

  #handleStepFailure(
    directoryIdText: string,
    failure: Extract<CatalogObject, { kind: 'failure' }>['failure'],
    startEpoch: number,
    signal: AbortSignal | undefined,
  ): AdvanceStepResult {
    if (!this.#isInvalidated(directoryIdText, startEpoch)) {
      this.#fetcher.state.recordDirectoryFailure(directoryIdText, failure)
      throw new DirectoryFailureError(failure)
    }
    if (!this.#fetcher.state.closed && !signal?.aborted) {
      return { outcome: 'invalidated', cursor: undefined }
    }
    throw new DirectoryFailureError(failure)
  }

  #isInvalidated(directoryIdText: string, startEpoch: number): boolean {
    return this.#fetcher.state.closed || this.#fetcher.state.directoryEpoch(directoryIdText) !== startEpoch
  }

  #prepareValidator(
    directoryIdText: string,
    targetPageIndex: number,
    localCursor: DirectoryPageChainValidator | undefined,
  ): {
    readonly validator: DirectoryPageChainValidator
    readonly replayedTarget?: CatalogPage
  } {
    // Never retain an overshot cursor across loop iterations; if a previously
    // cached target page was evicted concurrently, rewind cleanly from the cache.
    const reusableLocal = localCursor !== undefined && localCursor.nextPageIndex <= targetPageIndex
      ? localCursor
      : undefined
    const parked = reusableLocal ?? this.#fetcher.state.browseCache.getCursorFor(directoryIdText, targetPageIndex)
    const validator = parked ?? new DirectoryPageChainValidator({
      syntheticRootId: this.#fetcher.state.descriptor.syntheticRootId,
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
      const cached = this.#fetcher.state.browseCache.getPage(directoryIdText, validator.nextPageIndex)
      if (cached === undefined) break
      validator.accept(cached)
      if (cached.pageIndex === targetPageIndex) {
        return cached
      }
    }
    return undefined
  }
}

class InteractiveCatalogBrowseSession implements CatalogBrowseSession {
  readonly #fetcher: CatalogPageFetcher
  readonly #coordinator: CatalogBrowseCoordinator
  #activeCancel: AbortController | undefined
  #prefetch: SessionPrefetchSlot | undefined
  #generation = 0

  constructor(fetcher: CatalogPageFetcher, coordinator: CatalogBrowseCoordinator) {
    this.#fetcher = fetcher
    this.#coordinator = coordinator
  }

  async browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    const cancelReason = new DOMException('A newer browse request replaced this one', 'AbortError')
    const generation = ++this.#generation
    this.#takeActiveCancel()?.abort(cancelReason)
    const callCancel = new AbortController()
    this.#activeCancel = callCancel
    let unlinkCaller: () => void = () => undefined
    try {
      const { directoryCopy, directoryIdText } = this.#validateBrowseCall(
        directoryId,
        pageIndex,
        options.signal,
        cancelReason,
      )
      // Bind caller cancellation exclusively to this call's fresh controller so
      // aborting a superseded navigation can never poison a follow-up request.
      unlinkCaller = forwardAbort(options.signal, callCancel)
      const explicitRetry = options.explicitRetry ?? false
      const page = await this.#loadInteractivePage(
        directoryCopy,
        directoryIdText,
        pageIndex,
        explicitRetry,
        callCancel.signal,
        cancelReason,
      )
      if (
        generation === this.#generation &&
        !this.#fetcher.state.closed &&
        !callCancel.signal.aborted &&
        page.pageIndex + 1 < page.pageCount
      ) {
        this.#schedulePrefetch(directoryCopy, directoryIdText, page.pageIndex + 1)
      }
      return page
    } finally {
      unlinkCaller()
      if (this.#activeCancel === callCancel) {
        this.#activeCancel = undefined
      }
    }
  }

  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined {
    if (this.#fetcher.state.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#fetcher.state.peekPage(directoryIdText, pageIndex)
  }

  cancel(reason: unknown = new DOMException('Browse session cancelled', 'AbortError')): void {
    this.#generation += 1
    this.#takeActiveCancel()?.abort(reason)
    this.#takePrefetch()?.controller.abort(reason)
  }

  #validateBrowseCall(
    directoryId: Uint8Array,
    pageIndex: number,
    signal: AbortSignal | undefined,
    cancelReason: unknown,
  ): { readonly directoryCopy: Uint8Array<ArrayBuffer>; readonly directoryIdText: string } {
    try {
      this.#fetcher.state.requireOpen()
      signal?.throwIfAborted()
      const directoryIdText = identityText(directoryId, 'directory ID')
      requireNonNegativePageIndex(pageIndex)
      return { directoryCopy: directoryId.slice(), directoryIdText }
    } catch (error) {
      this.#takePrefetch()?.controller.abort(cancelReason)
      throw error
    }
  }

  async #loadInteractivePage(
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    signal: AbortSignal,
    cancelReason: unknown,
  ): Promise<CatalogPage> {
    if (this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined) {
      if (!this.#prefetchMatches(directoryIdText, pageIndex + 1)) {
        this.#takePrefetch()?.controller.abort(cancelReason)
      }
      return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
        signal,
        ...(explicitRetry ? { explicitRetry: true } : {}),
      })
    }
    const prefetch = this.#takePrefetch()
    if (
      prefetch !== undefined &&
      prefetch.directoryIdText === directoryIdText &&
      pageIndex >= prefetch.pageIndex
    ) {
      return this.#adoptPrefetchAndContinue(
        prefetch,
        directoryCopy,
        directoryIdText,
        pageIndex,
        explicitRetry,
        signal,
      )
    }
    prefetch?.controller.abort(cancelReason)
    return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
      signal,
      ...(explicitRetry ? { explicitRetry: true } : {}),
    })
  }

  async #adoptPrefetchAndContinue(
    prefetch: SessionPrefetchSlot,
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    // Transfer cancellation ownership of the detached prefetch slot to this
    // foreground call so cancelling the navigation stops the adopted RPC too.
    const unlinkPrefetch = forwardAbort(signal, prefetch.controller)
    let prefetched: CatalogPage | undefined
    try {
      prefetched = await awaitWithAbort(prefetch.promise, signal)
    } finally {
      unlinkPrefetch()
    }
    signal.throwIfAborted()
    if (prefetched !== undefined && prefetched.pageIndex === pageIndex) {
      return prefetched
    }
    // Continue through primary interactive browse when an adopted prefetch
    // yielded, invalidated, or only covered an earlier prefix page on the chain.
    return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
      signal,
      ...(explicitRetry ? { explicitRetry: true } : {}),
    })
  }

  #prefetchMatches(directoryIdText: string, pageIndex: number): boolean {
    return (
      this.#prefetch !== undefined &&
      this.#prefetch.directoryIdText === directoryIdText &&
      this.#prefetch.pageIndex === pageIndex
    )
  }

  #takeActiveCancel(): AbortController | undefined {
    const active = this.#activeCancel
    this.#activeCancel = undefined
    return active
  }

  #takePrefetch(): SessionPrefetchSlot | undefined {
    const active = this.#prefetch
    this.#prefetch = undefined
    return active
  }

  #schedulePrefetch(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
  ): void {
    if (
      this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined ||
      this.#prefetchMatches(directoryIdText, pageIndex)
    ) {
      return
    }
    this.#takePrefetch()?.controller.abort(new DOMException('Superseded by newer page prefetch', 'AbortError'))
    const controller = new AbortController()
    const slot: SessionPrefetchSlot = {
      directoryIdText,
      pageIndex,
      controller,
      promise: Promise.resolve(undefined),
    }
    const promise = this.#coordinator.prefetchPage(directoryId, directoryIdText, pageIndex, controller.signal)
      .finally(() => {
        if (this.#prefetch === slot) {
          this.#prefetch = undefined
        }
      })
    // Speculative background prefetches never surface transient rejections to the
    // UI unless adopted; protocol violations already invoke failProtocol first.
    promise.catch(() => undefined)
    this.#prefetch = Object.assign(slot, { promise })
  }
}

function forwardAbort(
  source: AbortSignal | undefined,
  target: AbortController,
): () => void {
  if (source === undefined) return () => undefined
  const abortTarget = () => {
    if (!target.signal.aborted) {
      target.abort(source.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
  }
  if (source.aborted) {
    abortTarget()
    return () => undefined
  }
  source.addEventListener('abort', abortTarget, { once: true })
  return () => source.removeEventListener('abort', abortTarget)
}
