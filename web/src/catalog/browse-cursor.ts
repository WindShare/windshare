import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import {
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
   * Loads `pageIndex` for interactive navigation, adopting this session's
   * in-flight request or prefetch when it matches `(directoryId, pageIndex)`,
   * cancelling unrelated session work immediately, and scheduling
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

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly explicitRetry: boolean
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly cursor: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'invalidated'; readonly cursor: undefined }
  | { readonly outcome: 'skip'; readonly cursor: DirectoryPageChainValidator | undefined }

interface SessionActiveTask {
  readonly directoryIdText: string
  readonly pageIndex: number
  readonly explicitRetry: boolean
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage>
}

interface SessionPrefetchSlot {
  readonly directoryIdText: string
  readonly pageIndex: number
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage | undefined>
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
  #activeTask: SessionActiveTask | undefined
  #activeCallerCancel: AbortController | undefined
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
    this.#takeCallerCancel()?.abort(cancelReason)
    const callerCancel = new AbortController()
    this.#activeCallerCancel = callerCancel
    let unlinkCaller: () => void = () => undefined
    try {
      const { directoryCopy, directoryIdText } = this.#validateBrowseCall(
        directoryId,
        pageIndex,
        options.signal,
        cancelReason,
      )
      const explicitRetry = options.explicitRetry ?? false
      const task = this.#resolveTaskForCall(
        directoryCopy,
        directoryIdText,
        pageIndex,
        explicitRetry,
        cancelReason,
      )
      unlinkCaller = linkCallerAbort(options.signal, callerCancel, (reason) => {
        if (this.#generation === generation) {
          task.controller.abort(reason)
        }
      })
      const page = await awaitWithAbort(task.promise, callerCancel.signal)
      if (
        generation === this.#generation &&
        !this.#fetcher.state.closed &&
        !callerCancel.signal.aborted &&
        page.pageIndex + 1 < page.pageCount
      ) {
        this.#schedulePrefetch(directoryCopy, directoryIdText, page.pageIndex + 1)
      }
      return page
    } finally {
      unlinkCaller()
      if (this.#activeCallerCancel === callerCancel) {
        this.#activeCallerCancel = undefined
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
    this.#takeCallerCancel()?.abort(reason)
    this.#takeActiveTask()?.controller.abort(reason)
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
      this.#abortSupersededWork(cancelReason)
      throw error
    }
  }

  #resolveTaskForCall(
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    cancelReason: unknown,
  ): SessionActiveTask {
    if (this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined) {
      this.#abortSupersededWork(cancelReason)
      return this.#startFreshTask(directoryCopy, directoryIdText, pageIndex, explicitRetry)
    }
    const active = this.#activeTask
    if (
      active !== undefined &&
      active.directoryIdText === directoryIdText &&
      pageIndex >= active.pageIndex &&
      (!explicitRetry || active.explicitRetry)
    ) {
      this.#takePrefetch()?.controller.abort(cancelReason)
      if (pageIndex === active.pageIndex) {
        return active
      }
      return this.#continueTask(
        active.controller,
        active.promise,
        directoryCopy,
        directoryIdText,
        pageIndex,
        explicitRetry,
      )
    }
    this.#takeActiveTask()?.controller.abort(cancelReason)
    const prefetch = this.#takePrefetch()
    if (
      prefetch !== undefined &&
      prefetch.directoryIdText === directoryIdText &&
      pageIndex >= prefetch.pageIndex
    ) {
      return this.#continueTask(
        prefetch.controller,
        prefetch.promise,
        directoryCopy,
        directoryIdText,
        pageIndex,
        explicitRetry,
      )
    }
    prefetch?.controller.abort(cancelReason)
    return this.#startFreshTask(directoryCopy, directoryIdText, pageIndex, explicitRetry)
  }

  #continueTask(
    controller: AbortController,
    prerequisite: Promise<CatalogPage | undefined>,
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
  ): SessionActiveTask {
    const rawPromise = prerequisite.then((resolved) => {
      if (resolved !== undefined && resolved.pageIndex === pageIndex) {
        return resolved
      }
      controller.signal.throwIfAborted()
      // Continue through primary interactive browse when an adopted prefetch
      // yielded/invalidated or only covered an earlier prefix page on the chain.
      return this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
        signal: controller.signal,
        ...(explicitRetry ? { explicitRetry: true } : {}),
      })
    })
    return this.#registerActiveTask(directoryIdText, pageIndex, explicitRetry, controller, rawPromise)
  }

  #startFreshTask(
    directoryCopy: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
  ): SessionActiveTask {
    const controller = new AbortController()
    const rawPromise = this.#coordinator.browsePage(directoryCopy, directoryIdText, pageIndex, {
      signal: controller.signal,
      ...(explicitRetry ? { explicitRetry: true } : {}),
    })
    return this.#registerActiveTask(directoryIdText, pageIndex, explicitRetry, controller, rawPromise)
  }

  #registerActiveTask(
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    controller: AbortController,
    rawPromise: Promise<CatalogPage>,
  ): SessionActiveTask {
    const task: SessionActiveTask = {
      directoryIdText,
      pageIndex,
      explicitRetry,
      controller,
      promise: Promise.resolve() as unknown as Promise<CatalogPage>,
    }
    const promise = rawPromise.finally(() => {
      if (this.#activeTask === task) {
        this.#activeTask = undefined
      }
    })
    // Prevent unhandled rejections if the caller cancels while the task settles.
    promise.catch(() => undefined)
    const registered = Object.assign(task, { promise })
    this.#activeTask = registered
    return registered
  }

  #abortSupersededWork(reason: unknown): void {
    this.#takeActiveTask()?.controller.abort(reason)
    this.#takePrefetch()?.controller.abort(reason)
  }

  #takeActiveTask(): SessionActiveTask | undefined {
    const active = this.#activeTask
    this.#activeTask = undefined
    return active
  }

  #takeCallerCancel(): AbortController | undefined {
    const active = this.#activeCallerCancel
    this.#activeCallerCancel = undefined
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
    if (this.#fetcher.state.peekPage(directoryIdText, pageIndex) !== undefined) {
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

function linkCallerAbort(
  source: AbortSignal | undefined,
  callerCancel: AbortController,
  onCallerAbort: (reason: unknown) => void,
): () => void {
  if (source === undefined) return () => undefined
  const abortWith = () => {
    const reason = source.reason ?? new DOMException('Operation aborted', 'AbortError')
    onCallerAbort(reason)
    callerCancel.abort(reason)
  }
  if (source.aborted) {
    abortWith()
    return () => undefined
  }
  source.addEventListener('abort', abortWith, { once: true })
  return () => source.removeEventListener('abort', abortWith)
}
