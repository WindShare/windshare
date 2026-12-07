import {
  CatalogClientError,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import {
  type CatalogPageFetcher,
  identityText,
  requireNonNegativePageIndex,
} from './page-fetcher'
import type { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
} from './records'

export interface CatalogBrowseSession {
  /**
   * Loads `pageIndex` for interactive navigation, reusing this session's
   * in-flight prefetch when it covers `(directoryId, pageIndex)` or an earlier
   * page on the same directory's forward chain via `WireFlightPool`, cancelling
   * superseded session work immediately, and scheduling `pageIndex + 1` in the
   * background once the page resolves.
   */
  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options?: CatalogRequestOptions,
  ): Promise<CatalogPage>
  /**
   * Synchronous, non-mutating cache probe across committed storage and the
   * browse LRU. Validates `directoryId` and `pageIndex` before returning
   * `undefined` when uncached, out of range, or closed.
   */
  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined
  cancel(reason?: unknown): void
}

interface CoordinatorBrowseOptions extends CatalogRequestOptions {
  readonly onFlightJoined?: (pageIndex: number) => void
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
  readonly onFlightJoined?: (pageIndex: number) => void
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly cursor: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'invalidated'; readonly cursor: undefined }
  | { readonly outcome: 'skip'; readonly cursor: DirectoryPageChainValidator | undefined }

interface SessionPrefetchSlot {
  readonly directoryIdText: string
  readonly pageIndex: number
  readonly controller: AbortController
}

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

  /**
   * Loads `pageIndex` interactively, reusing cached pages and active
   * `WireFlightPool` flights along the directory's forward chain.
   */
  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: CoordinatorBrowseOptions = {},
  ): Promise<CatalogPage> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const explicitRetry = options.explicitRetry ?? false
    const fastHit = this.#fetcher.state.readBrowsePage(directoryIdText, pageIndex)
    if (fastHit !== undefined) {
      return fastHit
    }
    this.#fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

    const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
      signal: options.signal,
      speculative: false,
      explicitRetry,
      ...(options.onFlightJoined === undefined ? {} : { onFlightJoined: options.onFlightJoined }),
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
    const fastHit = this.#fetcher.state.readBrowsePage(directoryIdText, pageIndex)
    if (fastHit !== undefined) return fastHit
    if (this.#fetcher.state.hasCachedFailure(directoryIdText)) return undefined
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
    return this.#fetcher.runProtocolGuarded(async () => {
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
    })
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
    const fastHit = this.#fetcher.state.readBrowsePage(directoryIdText, targetPageIndex)
    if (fastHit !== undefined) return { done: true, page: fastHit }
    if (options.speculative) {
      if (this.#fetcher.state.hasCachedFailure(directoryIdText)) {
        return { done: true, page: undefined }
      }
    } else {
      this.#fetcher.state.checkCachedFailure(directoryIdText, options.explicitRetry)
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
    const { validator, replayedTarget } = this.#fetcher.state.resumeBrowseCursor(
      directoryIdText,
      targetPageIndex,
      localCursor,
    )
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
        directoryId,
        directoryIdText,
        targetPageIndex,
        validator,
        startEpoch,
        options.signal,
        options.onFlightJoined,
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
    onFlightJoined?: (pageIndex: number) => void,
  ): Promise<AdvanceStepResult> {
    let targetPage: CatalogPage | undefined
    await this.#fetcher.pipelineContinuationPages({
      directoryId,
      directoryIdText,
      generation: validator.generation!.slice(),
      startPageIndex: validator.nextPageIndex,
      pageCount: targetPageIndex + 1,
      priority: 'interactive',
      signal,
      shouldContinue: () => this.#fetcher.state.isDirectoryFresh(directoryIdText, startEpoch),
      ...(onFlightJoined === undefined ? {} : { onFlightJoined }),
      onPage: (page) => {
        // Always validate authenticated responses and single-generation consistency before
        // checking epoch invalidation so protocol violations still trigger failProtocol.
        this.#fetcher.state.acceptValidatedPage(validator, page)
        if (!this.#fetcher.state.publishVerifiedBrowsePage(directoryIdText, page, {
          validator,
          expectedEpoch: startEpoch,
        })) {
          return 'stop'
        }
        if (page.pageIndex === targetPageIndex) targetPage = page
        return 'continue'
      },
    })
    return targetPage === undefined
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
    const result = options.speculative
      ? await this.#fetcher.fetchSpeculativePage(directoryIdText, request, {
          signal: options.signal,
          startEpoch,
          validator,
        })
      : await this.#fetcher.fetchInteractivePage(directoryIdText, request, {
          signal: options.signal,
          explicitRetry: options.explicitRetry,
          startEpoch,
          validator,
          ...(options.onFlightJoined === undefined ? {} : { onFlightJoined: options.onFlightJoined }),
        })
    if (result.kind === 'skipped') return { outcome: 'skip', cursor: validator }
    if (result.kind === 'invalidated') return { outcome: 'invalidated', cursor: undefined }
    options.signal?.throwIfAborted()
    if (result.kind === 'published') {
      return { outcome: 'page', page: result.page, cursor: result.validator }
    }
    if (result.kind === 'cached') {
      return this.#acceptStepPage(directoryIdText, result.page, validator, startEpoch)
    }
    if (result.object.kind === 'failure') {
      return this.#handleStepFailure(directoryIdText, result.object.failure, options.signal)
    }
    return this.#acceptStepPage(directoryIdText, result.object.page, validator, startEpoch)
  }

  #acceptStepPage(
    directoryIdText: string,
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
  ): AdvanceStepResult {
    // Always validate authenticated responses and single-generation consistency
    // before checking epoch invalidation so protocol violations still failProtocol.
    this.#fetcher.state.acceptValidatedPage(validator, page)
    if (!this.#fetcher.state.publishVerifiedBrowsePage(directoryIdText, page, {
      validator,
      expectedEpoch: startEpoch,
    })) {
      return { outcome: 'invalidated', cursor: undefined }
    }
    return { outcome: 'page', page, cursor: validator }
  }

  #handleStepFailure(
    directoryIdText: string,
    failure: Extract<CatalogObject, { kind: 'failure' }>['failure'],
    signal: AbortSignal | undefined,
  ): AdvanceStepResult {
    if (
      !this.#fetcher.state.closed &&
      !signal?.aborted &&
      this.#fetcher.state.committedDirectory(directoryIdText) !== undefined
    ) {
      return { outcome: 'invalidated', cursor: undefined }
    }
    throw new DirectoryFailureError(failure)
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

  #loadInteractivePage(
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    signal: AbortSignal,
    cancelReason: unknown,
  ): Promise<CatalogPage> {
    const requestOptions: CatalogRequestOptions = {
      signal,
      ...(explicitRetry ? { explicitRetry: true } : {}),
    }
    if (this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined) {
      if (!this.#prefetchMatches(directoryIdText, pageIndex + 1)) {
        this.#takePrefetch()?.controller.abort(cancelReason)
      }
      return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, requestOptions)
    }
    const prefetch = this.#takePrefetch()
    if (
      prefetch !== undefined &&
      prefetch.directoryIdText === directoryIdText &&
      pageIndex >= prefetch.pageIndex
    ) {
      return this.#browseWithAdoptedPrefetch(
        prefetch,
        directoryCopy,
        directoryIdText,
        pageIndex,
        requestOptions,
        cancelReason,
      )
    }
    prefetch?.controller.abort(cancelReason)
    return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, requestOptions)
  }

  async #browseWithAdoptedPrefetch(
    prefetch: SessionPrefetchSlot,
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    requestOptions: CatalogRequestOptions,
    cancelReason: unknown,
  ): Promise<CatalogPage> {
    // Keep the detached prefetch waiter alive across any async steps before
    // WireFlightPool.joinActive, release it immediately once this foreground
    // call joins that flight (preventing duplicate post-flight validation or
    // failProtocol calls), and abort it synchronously if foreground cancels.
    let unlinkPrefetch: () => void = () => undefined
    const releasePrefetch = (): void => {
      unlinkPrefetch()
      unlinkPrefetch = () => undefined
      if (!prefetch.controller.signal.aborted) {
        prefetch.controller.abort(cancelReason)
      }
    }
    unlinkPrefetch = forwardAbort(requestOptions.signal, prefetch.controller)
    try {
      return await this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
        ...requestOptions,
        onFlightJoined: (joinedPageIndex) => {
          if (joinedPageIndex === prefetch.pageIndex) {
            releasePrefetch()
          }
        },
      })
    } finally {
      releasePrefetch()
    }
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
    }
    this.#prefetch = slot
    // Speculative background prefetches never surface transient rejections to the
    // UI directly; foreground callers share active wire flights through
    // WireFlightPool, and protocol violations already invoke failProtocol first.
    void this.#coordinator.prefetchPage(directoryId, directoryIdText, pageIndex, controller.signal)
      .finally(() => {
        if (this.#prefetch === slot) {
          this.#prefetch = undefined
        }
      })
      .catch(() => undefined)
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
