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
  readonly directoryIdText: string
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage>
  waiters: number
  invalidated: boolean
}

interface DirectoryInvalidationFence {
  readonly directoryIdText: string
  invalidated: boolean
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly clearFailureOnPage0: boolean
  readonly fence: DirectoryInvalidationFence
}

type BeforeAdvanceOutcome =
  | { readonly kind: 'hit'; readonly page: CatalogPage }
  | { readonly kind: 'miss'; readonly clearFailureOnPage0: boolean }

type RecheckBeforeStepOutcome =
  | { readonly kind: 'done'; readonly page: CatalogPage | undefined }
  | {
      readonly kind: 'continue'
      readonly validator: DirectoryPageChainValidator | undefined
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
  /** All unsettled step flights, including aborted or invalidated flights detached from #flights. */
  readonly #pendingFlights = new Set<BrowseStepFlight>()
  /** Active browse/prefetch scopes indexed by directory for O(1) per-directory invalidation. */
  readonly #invalidationFences = new Map<string, Set<DirectoryInvalidationFence>>()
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
    // Mark every active scope and unsettled flight for this directory as invalidated
    // without aborting in-flight primary browse waiters, so late settlements return
    // cleanly to their callers while never resurrecting cleared browse cache state.
    const fences = this.#invalidationFences.get(directoryIdText)
    if (fences !== undefined) {
      for (const fence of fences) {
        fence.invalidated = true
      }
    }
    for (const flight of this.#pendingFlights) {
      if (flight.directoryIdText !== directoryIdText) continue
      flight.invalidated = true
      if (this.#flights.get(flight.key) === flight) {
        this.#flights.delete(flight.key)
      }
    }
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    this.#flights.clear()
    for (const fences of this.#invalidationFences.values()) {
      for (const fence of fences) {
        fence.invalidated = true
      }
    }
    const pending: Promise<unknown>[] = []
    for (const flight of this.#pendingFlights) {
      flight.invalidated = true
      if (!flight.controller.signal.aborted) {
        flight.controller.abort(reason)
      }
      pending.push(flight.promise)
    }
    this.#cache.clear()
    return pending
  }

  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    const explicitRetry = options.explicitRetry ?? false
    const fence = this.#openFence(directoryIdText)
    try {
      const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, options.signal)
      if (fastHit !== undefined) return fastHit

      let clearFailureOnPage0 = false
      if (!fence.invalidated) {
        const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
        this.#runtime.requireOpen()
        options.signal?.throwIfAborted()
        if (cachedFailure !== undefined) this.#runtime.admitRetry(cachedFailure, explicitRetry)
        clearFailureOnPage0 = cachedFailure !== undefined
      }
      if (fence.invalidated) {
        const resolved = await this.#resolveBeforeAdvance(
          directoryIdText,
          pageIndex,
          explicitRetry,
          options.signal,
          fence,
        )
        if (resolved.kind === 'hit') return resolved.page
        clearFailureOnPage0 = resolved.clearFailureOnPage0
      }

      const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
        signal: options.signal,
        speculative: false,
        clearFailureOnPage0,
        fence,
      })
      if (result === undefined) {
        throw new CatalogClientError('Primary catalog browse page did not complete')
      }
      return result
    } finally {
      this.#closeFence(fence)
    }
  }

  async prefetchPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<void> {
    if (this.#runtime.closed || signal?.aborted) return
    const fence = this.#openFence(directoryIdText)
    try {
      const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, signal)
      if (fastHit !== undefined || fence.invalidated) return
      const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
      if (cachedFailure !== undefined || fence.invalidated || this.#runtime.closed || signal?.aborted) return
      await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
        signal,
        speculative: true,
        clearFailureOnPage0: false,
        fence,
      })
    } catch {
      // Speculative prefetch never surfaces transient failures to the active view;
      // authenticated protocol violations already invoke failProtocol before rejecting.
    } finally {
      this.#closeFence(fence)
    }
  }

  async #resolveBeforeAdvance(
    directoryIdText: string,
    pageIndex: number,
    explicitRetry: boolean,
    signal: AbortSignal | undefined,
    fence: DirectoryInvalidationFence,
  ): Promise<BeforeAdvanceOutcome> {
    for (;;) {
      fence.invalidated = false
      const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, signal)
      if (fastHit !== undefined) return { kind: 'hit', page: fastHit }
      if (fence.invalidated) continue

      const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
      this.#runtime.requireOpen()
      signal?.throwIfAborted()
      if (cachedFailure !== undefined) this.#runtime.admitRetry(cachedFailure, explicitRetry)
      if (fence.invalidated) continue

      return { kind: 'miss', clearFailureOnPage0: cachedFailure !== undefined }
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
    let clearFailureOnPage0 = options.clearFailureOnPage0
    let checkCache = false
    for (;;) {
      this.#runtime.requireOpen()
      options.signal?.throwIfAborted()
      if (checkCache) {
        const recheck = await this.#recheckBeforeStep(
          directoryIdText,
          targetPageIndex,
          localValidator,
          clearFailureOnPage0,
          options,
        )
        if (recheck.kind === 'done') return recheck.page
        localValidator = recheck.validator
        clearFailureOnPage0 = recheck.clearFailureOnPage0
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
        { ...options, clearFailureOnPage0 },
      )
      localValidator = step.validator
      const completion = this.#completeAdvanceStep(step, targetPageIndex)
      if (completion.done) return completion.page
    }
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

  async #recheckBeforeStep(
    directoryIdText: string,
    targetPageIndex: number,
    validator: DirectoryPageChainValidator | undefined,
    clearFailureOnPage0: boolean,
    options: AdvanceStepOptions,
  ): Promise<RecheckBeforeStepOutcome> {
    if (!options.fence.invalidated) {
      const fastHit = await this.#tryCachedPage(directoryIdText, targetPageIndex, options.signal)
      if (fastHit !== undefined) return { kind: 'done', page: fastHit }
      if (!options.fence.invalidated) {
        return { kind: 'continue', validator, clearFailureOnPage0 }
      }
    }
    if (options.speculative) return { kind: 'done', page: undefined }
    const resolved = await this.#resolveBeforeAdvance(
      directoryIdText,
      targetPageIndex,
      false,
      options.signal,
      options.fence,
    )
    if (resolved.kind === 'hit') return { kind: 'done', page: resolved.page }
    return { kind: 'continue', validator: undefined, clearFailureOnPage0: resolved.clearFailureOnPage0 }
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
    if (flight === undefined || flight.invalidated || flight.controller.signal.aborted) return undefined
    return flight
  }

  #openFence(directoryIdText: string): DirectoryInvalidationFence {
    const fence: DirectoryInvalidationFence = { directoryIdText, invalidated: false }
    let fences = this.#invalidationFences.get(directoryIdText)
    if (fences === undefined) {
      fences = new Set()
      this.#invalidationFences.set(directoryIdText, fences)
    }
    fences.add(fence)
    return fence
  }

  #closeFence(fence: DirectoryInvalidationFence): void {
    const fences = this.#invalidationFences.get(fence.directoryIdText)
    if (fences === undefined) return
    fences.delete(fence)
    if (fences.size === 0) {
      this.#invalidationFences.delete(fence.directoryIdText)
    }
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
      directoryIdText,
      controller,
      promise: Promise.resolve() as unknown as Promise<CatalogPage>,
      waiters: 0,
      invalidated: false,
    }
    this.#pendingFlights.add(flight)
    const promise = this.#executeStep(
      directoryIdText,
      flight,
      request,
      validator,
      options.clearFailureOnPage0,
      controller.signal,
    ).finally(() => {
      releaseSlot()
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingFlights.delete(flight)
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight: BrowseStepFlight = Object.assign(flight, { promise })
    if (!activeFlight.invalidated) {
      this.#flights.set(key, activeFlight)
    }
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
    flight: BrowseStepFlight,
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
      if (!this.#runtime.closed && !flight.invalidated) {
        // Clear any superseded failure in the backing store before caching the
        // page so a storage error cannot leave browse cache and store diverged.
        if (request.pageIndex === 0 && clearFailureOnPage0) {
          await this.#runtime.clearSupersededFailure(directoryIdText)
        }
        if (!this.#runtime.closed && !flight.invalidated) {
          this.#cache.recordPage(page, validator)
        }
      }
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
      this.deleteDirectory(directoryIdText)
      return await this.#runtime.failProtocol(new CatalogClientError(error.message, { cause: error }))
    }
    if (error instanceof CatalogProtocolViolation) {
      this.deleteDirectory(directoryIdText)
      return await this.#runtime.failProtocol(error.reason)
    }
    if (error instanceof DirectoryFailureError && !flight.invalidated) {
      this.deleteDirectory(directoryIdText)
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
