import {
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import {
  type AbortReleaseHandoff,
  type CatalogPageFetcher,
  identityText,
  requireNonNegativePageIndex,
} from './page-fetcher'
import { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
} from './records'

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
 * One-shot release handle carrying superseded request/prefetch controllers
 * from a single `CatalogBrowseSession` into `CatalogBrowseCoordinator`.
 * Releasing only after a matching wire flight registers its new waiter keeps
 * flight adoption explicit and independent of pre-await execution timing.
 */
class BrowseSlotHandoff implements AbortReleaseHandoff {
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

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
  readonly handoff: BrowseSlotHandoff | undefined
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly cursor: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'invalidated'; readonly cursor: undefined }
  | { readonly outcome: 'skip'; readonly cursor: DirectoryPageChainValidator | undefined }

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
    handoff?: BrowseSlotHandoff,
  ): Promise<CatalogPage> {
    try {
      this.#fetcher.state.requireOpen()
      options.signal?.throwIfAborted()
      const explicitRetry = options.explicitRetry ?? false
      if (explicitRetry) {
        // Explicit retry must never adopt a speculative prefetch or prior
        // waiter; detach them before inspecting cache or active flights.
        handoff?.release()
      }
      const fastHit = this.#fetcher.state.readCachedPage(directoryIdText, pageIndex)
      if (fastHit !== undefined) {
        handoff?.release()
        return fastHit
      }
      this.#fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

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
    if (this.#fetcher.state.closed || signal?.aborted) return
    try {
      const fastHit = this.#fetcher.state.readCachedPage(directoryIdText, pageIndex)
      if (fastHit !== undefined) return
      if (this.#fetcher.state.store.loadFailure(directoryIdText) !== undefined) return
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
          directoryIdText,
          targetPageIndex,
          localCursor,
          validatorEpoch,
          options,
        )
        if (recheck.done) return recheck.page
        localCursor = recheck.cursor
        validatorEpoch = recheck.epoch
      }
      checkState = true

      const step = await this.#advanceOneStep(
        directoryId,
        directoryIdText,
        targetPageIndex,
        localCursor,
        validatorEpoch,
        options,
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
      options.handoff?.release()
      return { outcome: 'page', page: replayedTarget, cursor: validator }
    }
    // Speculative prefetch only advances one immediate frontier page; it never
    // rewinds evicted earlier pages in the background.
    if (options.speculative && validator.nextPageIndex !== targetPageIndex) {
      return { outcome: 'skip', cursor: validator }
    }
    const pageIndex = validator.nextPageIndex
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    return this.#fetchAndAcceptStep(directoryIdText, request, validator, startEpoch, options)
  }

  async #fetchAndAcceptStep(
    directoryIdText: string,
    request: CatalogPageRequest,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
    options: AdvanceStepOptions,
  ): Promise<AdvanceStepResult> {
    let opened: CatalogObject
    if (options.speculative) {
      const result = await this.#fetcher.fetchSpeculativePage(directoryIdText, request, options.signal)
      if (result.kind === 'skipped') return { outcome: 'skip', cursor: validator }
      opened = result.object
    } else {
      const result = await this.#fetcher.fetchInteractivePage(directoryIdText, request, {
        signal: options.signal,
        joinInflight: !options.explicitRetry,
        explicitRetry: options.explicitRetry,
        startEpoch,
        ...(options.handoff === undefined ? {} : { handoff: options.handoff }),
      })
      if (result.kind === 'invalidated') return { outcome: 'invalidated', cursor: undefined }
      if (result.kind === 'cached') {
        return this.#acceptStepPage(directoryIdText, result.page, validator, startEpoch)
      }
      opened = result.object
    }
    options.signal?.throwIfAborted()
    if (opened.kind === 'failure') {
      return this.#handleStepFailure(directoryIdText, opened.failure, startEpoch, options.signal)
    }
    return this.#acceptStepPage(directoryIdText, opened.page, validator, startEpoch)
  }

  async #acceptStepPage(
    directoryIdText: string,
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
    startEpoch: number,
  ): Promise<AdvanceStepResult> {
    // Always validate authenticated responses and single-generation consistency
    // before checking epoch invalidation so protocol violations still failProtocol.
    try {
      this.#fetcher.state.acceptValidatedPage(validator, page)
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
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
  #activeRequest: AbortController | undefined
  #prefetchController: AbortController | undefined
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
    const handoff = new BrowseSlotHandoff(
      [this.#takeRequest(), this.#takePrefetch()],
      cancelReason,
    )
    const requestController = new AbortController()
    const unlinkCallerSignal = linkAbortSignal(options.signal, requestController)
    this.#activeRequest = requestController
    try {
      this.#fetcher.state.requireOpen()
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
        !this.#fetcher.state.closed &&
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
    if (this.#fetcher.state.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#fetcher.state.peekPage(directoryIdText, pageIndex)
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
    if (this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined) {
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
