import { CatalogBrowseCache, type CatalogBrowseCacheLimits } from './browse-cache'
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
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage>
  waiters: number
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly clearFailureOnPage0: boolean
}

type AdvanceStepResult =
  | { readonly outcome: 'page'; readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator | undefined }
  | { readonly outcome: 'skip'; readonly validator: DirectoryPageChainValidator | undefined }

/**
 * Owns on-demand forward cursor fetches, per-(directory, page) flight
 * deduplication, and bounded LRU browse caching independently of
 * `CatalogPageStore`.
 */
export class CatalogBrowseCoordinator {
  readonly #runtime: CatalogClientRuntime
  readonly #cache: CatalogBrowseCache
  /** Joinable, non-aborted active flights keyed by `${directoryIdText}#${pageIndex}`. */
  readonly #flights = new Map<string, BrowseStepFlight>()
  /** All unsettled step promises, including aborted flights detached from #flights. */
  readonly #pendingCleanup = new Set<Promise<unknown>>()
  #activeSpeculativeFetches = 0

  constructor(runtime: CatalogClientRuntime, limits?: CatalogBrowseCacheLimits) {
    this.#runtime = runtime
    this.#cache = new CatalogBrowseCache(limits)
  }

  peekCachedPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    return this.#cache.peekPage(directoryIdText, pageIndex)
  }

  cachedPages(directoryIdText: string): readonly CatalogPage[] {
    return this.#cache.cachedPages(directoryIdText)
  }

  contiguousPrefix(directoryIdText: string): readonly CatalogPage[] | undefined {
    return this.#cache.contiguousPrefix(directoryIdText)
  }

  deleteDirectory(directoryIdText: string): void {
    this.#cache.delete(directoryIdText)
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    const flights = [...this.#flights.values()]
    this.#flights.clear()
    for (const flight of flights) {
      if (!flight.controller.signal.aborted) {
        flight.controller.abort(reason)
      }
    }
    this.#cache.clear()
    return [...this.#pendingCleanup]
  }

  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, options.signal)
    if (fastHit !== undefined) return fastHit

    const explicitRetry = options.explicitRetry ?? false
    const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    if (cachedFailure !== undefined) this.#runtime.admitRetry(cachedFailure, explicitRetry)

    const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
      signal: options.signal,
      speculative: false,
      clearFailureOnPage0: cachedFailure !== undefined,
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
      const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, signal)
      if (fastHit !== undefined) return
      const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
      if (cachedFailure !== undefined || this.#runtime.closed || signal?.aborted) return
      await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
        signal,
        speculative: true,
        clearFailureOnPage0: false,
      })
    } catch {
      // Speculative prefetch never surfaces transient failures to the active view;
      // authenticated protocol violations already invoke failProtocol before rejecting.
    }
  }

  async #tryCachedPage(
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<CatalogPage | undefined> {
    const committed = await this.#runtime.loadCommittedPageById(directoryIdText, pageIndex, signal)
    if (committed !== undefined) return committed
    const cached = this.#cache.getPage(directoryIdText, pageIndex)
    if (cached !== undefined) return cached
    const knownCount = this.#cache.knownPageCount(directoryIdText)
    if (knownCount !== undefined && pageIndex >= knownCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return undefined
  }

  async #advanceToPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    targetPageIndex: number,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    let localValidator: DirectoryPageChainValidator | undefined
    let checkCache = false
    for (;;) {
      this.#runtime.requireOpen()
      options.signal?.throwIfAborted()
      if (checkCache) {
        const fastHit = await this.#tryCachedPage(directoryIdText, targetPageIndex, options.signal)
        if (fastHit !== undefined) return fastHit
      }
      checkCache = true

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
      if (step.outcome === 'skip') return undefined
      if (step.page.pageIndex === targetPageIndex) {
        return step.page
      }
      if (targetPageIndex >= step.page.pageCount) {
        throw new RangeError('Catalog page index is outside the directory')
      }
    }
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
      this.#cache.getCursorFor(directoryIdText, targetPageIndex) ??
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
      const page = this.#cache.getPage(directoryIdText, validator.nextPageIndex)
      if (page === undefined) return undefined
      if (validator.generationText !== '' && page.generationText !== validator.generationText) return undefined
      validator.accept(page)
      if (page.pageIndex === targetPageIndex) return page
    }
    return undefined
  }

  #activeFlight(directoryIdText: string, pageIndex: number): BrowseStepFlight | undefined {
    const flight = this.#flights.get(flightKey(directoryIdText, pageIndex))
    if (flight === undefined || flight.controller.signal.aborted) return undefined
    return flight
  }

  async #runStep(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    const releaseSlot = this.#acquireSlot(options.speculative)
    if (releaseSlot === undefined) return undefined
    const pageIndex = validator.nextPageIndex
    const key = flightKey(directoryIdText, pageIndex)
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    const controller = new AbortController()
    const flight: BrowseStepFlight = {
      key,
      controller,
      promise: Promise.resolve() as unknown as Promise<CatalogPage>,
      waiters: 0,
    }
    const promise = this.#executeStep(
      directoryIdText,
      request,
      validator,
      options.clearFailureOnPage0,
      controller.signal,
    ).finally(() => {
      releaseSlot()
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingCleanup.delete(promise)
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    this.#pendingCleanup.add(promise)
    const activeFlight: BrowseStepFlight = Object.assign(flight, { promise })
    this.#flights.set(key, activeFlight)
    return this.#awaitFlight(activeFlight, options.signal)
  }

  #acquireSlot(speculative: boolean): (() => void) | undefined {
    if (speculative) {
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
    return this.#runtime.acquirePrimaryPageFetch()
  }

  async #executeStep(
    directoryIdText: string,
    request: CatalogPageRequest,
    validator: DirectoryPageChainValidator,
    clearFailureOnPage0: boolean,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    try {
      const opened = await this.#runtime.fetchAndDecodePage(request, signal)
      signal.throwIfAborted()
      const page = this.#unwrapOpenedPage(request, opened)
      validator.accept(page)
      if (!this.#runtime.closed) {
        // Clear any superseded failure in the backing store before caching the
        // page so a storage error cannot leave browse cache and store diverged.
        if (request.pageIndex === 0 && clearFailureOnPage0) {
          await this.#runtime.clearSupersededFailure(directoryIdText)
        }
        if (!this.#runtime.closed) {
          this.#cache.recordPage(page, validator)
        }
      }
      return page
    } catch (error) {
      return this.#handleStepError(directoryIdText, error)
    }
  }

  #unwrapOpenedPage(request: CatalogPageRequest, opened: CatalogObject): CatalogPage {
    if (opened.kind === 'page') return opened.page
    if (request.pageIndex !== 0) {
      throw new CatalogPageValidationError('Unexpected directory failure on continuation page')
    }
    throw new DirectoryFailureError(opened.failure)
  }

  async #handleStepError(directoryIdText: string, error: unknown): Promise<never> {
    if (error instanceof CatalogPageValidationError) {
      this.#cache.delete(directoryIdText)
      return await this.#runtime.failProtocol(new CatalogClientError(error.message, { cause: error }))
    }
    if (error instanceof CatalogProtocolViolation) {
      this.#cache.delete(directoryIdText)
      return await this.#runtime.failProtocol(error.reason)
    }
    if (error instanceof DirectoryFailureError) {
      this.#cache.delete(directoryIdText)
      await this.#runtime.persistBrowseFailure(directoryIdText, error.failure, error)
    }
    throw error
  }

  async #awaitFlight(
    flight: BrowseStepFlight,
    signal: AbortSignal | undefined,
  ): Promise<CatalogPage> {
    flight.waiters += 1
    try {
      return await awaitWithAbort(flight.promise, signal)
    } finally {
      flight.waiters -= 1
      if (flight.waiters === 0) {
        // Detach immediately before aborting so a rapid follow-up request on the
        // same (directory, page) starts a clean RPC instead of inheriting this AbortError.
        if (this.#flights.get(flight.key) === flight) {
          this.#flights.delete(flight.key)
        }
        if (!flight.controller.signal.aborted) {
          flight.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
        }
      }
    }
  }
}

function flightKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}
