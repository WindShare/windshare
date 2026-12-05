import { CatalogBrowseCache, type CatalogBrowseCacheLimits } from './browse-cache'
import type { CatalogPageSlotPool } from './page-pipeline'
import type { CachedDirectoryFailure } from './page-store'
import {
  CatalogPageValidationError,
  DirectoryPageChainValidator,
} from './page-validator'
import type {
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
  DirectoryFailure,
} from './records'

export interface BrowsePageOptions {
  readonly signal?: AbortSignal
  readonly explicitRetry?: boolean
}

export interface BrowsedCatalogPage {
  readonly page: CatalogPage
  /** Exact directory omission total once terminal is reached or the directory is committed. */
  readonly omittedCount: bigint | undefined
}

export interface CatalogBrowseHost {
  readonly syntheticRootId: string
  readonly maximumConcurrentLoads: number
  readonly pageSlots: CatalogPageSlotPool
  readonly isClosed: () => boolean
  readonly activeDirectoryLoads: () => number
  readonly loadCommittedPage: (
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ) => Promise<BrowsedCatalogPage | undefined>
  readonly loadFailure: (directoryIdText: string) => Promise<CachedDirectoryFailure | undefined>
  readonly admitRetry: (cached: CachedDirectoryFailure, explicitRetry: boolean) => void
  readonly fetchAndDecodePage: (
    request: CatalogPageRequest,
    signal: AbortSignal,
  ) => Promise<CatalogObject>
  readonly failProtocol: (reason: unknown) => Promise<never>
  readonly persistFailure: (directoryIdText: string, failure: DirectoryFailure, cause: unknown) => Promise<void>
  readonly clearSupersededFailure: (directoryIdText: string) => Promise<void>
  readonly directoryFailureError: (failure: DirectoryFailure) => Error
  readonly clientError: (message: string, options?: ErrorOptions) => Error
  readonly isProtocolViolation: (error: unknown) => { readonly reason: unknown } | undefined
  readonly isDirectoryFailure: (error: unknown) => DirectoryFailure | undefined
}

interface BrowseStepFlight {
  readonly pageIndex: number
  readonly controller: AbortController
  readonly promise: Promise<CatalogPage>
  waiters: number
}

interface AdvanceStepOptions {
  readonly signal: AbortSignal | undefined
  readonly speculative: boolean
  readonly clearFailureOnPage0: boolean
}

/**
 * Owns on-demand forward cursor fetches, per-directory flight deduplication,
 * and bounded LRU browse caching independently of `CatalogPageStore`.
 */
export class CatalogBrowseCoordinator {
  readonly #host: CatalogBrowseHost
  readonly #cache: CatalogBrowseCache
  readonly #flights = new Map<string, BrowseStepFlight>()
  #activePrimaryFetches = 0

  constructor(host: CatalogBrowseHost, limits?: CatalogBrowseCacheLimits) {
    this.#host = host
    this.#cache = new CatalogBrowseCache(limits)
  }

  get activePrimaryFetches(): number {
    return this.#activePrimaryFetches
  }

  contiguousPrefix(directoryIdText: string): readonly CatalogPage[] | undefined {
    return this.#cache.contiguousPrefix(directoryIdText)
  }

  deleteDirectory(directoryIdText: string): void {
    this.#cache.delete(directoryIdText)
  }

  abortAndCollectPending(reason: unknown): readonly Promise<CatalogPage>[] {
    const flights = [...this.#flights.values()]
    for (const flight of flights) {
      flight.controller.abort(reason)
    }
    this.#flights.clear()
    this.#cache.clear()
    return flights.map((flight) => flight.promise)
  }

  async browsePage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    options: BrowsePageOptions = {},
  ): Promise<BrowsedCatalogPage> {
    const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, options.signal)
    if (fastHit !== undefined) return fastHit

    const explicitRetry = options.explicitRetry ?? false
    const cachedFailure = await this.#host.loadFailure(directoryIdText)
    this.#requireOpen()
    options.signal?.throwIfAborted()
    if (cachedFailure !== undefined) this.#host.admitRetry(cachedFailure, explicitRetry)

    const result = await this.#advanceToPage(directoryId, directoryIdText, pageIndex, {
      signal: options.signal,
      speculative: false,
      clearFailureOnPage0: cachedFailure !== undefined,
    })
    if (result === undefined) {
      throw this.#host.clientError('Primary catalog browse page did not complete')
    }
    return result
  }

  async prefetchPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<void> {
    if (this.#host.isClosed() || signal?.aborted) return
    try {
      const fastHit = await this.#tryCachedPage(directoryIdText, pageIndex, signal)
      if (fastHit !== undefined) return
      const cachedFailure = await this.#host.loadFailure(directoryIdText)
      if (cachedFailure !== undefined || this.#host.isClosed() || signal?.aborted) return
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
  ): Promise<BrowsedCatalogPage | undefined> {
    const committed = await this.#host.loadCommittedPage(directoryIdText, pageIndex, signal)
    this.#requireOpen()
    signal?.throwIfAborted()
    if (committed !== undefined) return committed
    const cached = this.#cache.getPage(directoryIdText, pageIndex)
    if (cached !== undefined) {
      return Object.freeze({ page: cached.page, omittedCount: cached.omittedCount })
    }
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
  ): Promise<BrowsedCatalogPage | undefined> {
    let localValidator: DirectoryPageChainValidator | undefined
    let checkCache = false
    for (;;) {
      this.#requireOpen()
      options.signal?.throwIfAborted()
      if (checkCache) {
        const fastHit = await this.#tryCachedPage(directoryIdText, targetPageIndex, options.signal)
        if (fastHit !== undefined) return fastHit
      }
      checkCache = true

      const step = await this.#advanceOneStep(
        directoryId,
        directoryIdText,
        targetPageIndex,
        localValidator,
        options,
      )
      localValidator = step.validator
      if (step.outcome === 'skip') return undefined
      if (step.outcome === 'retry') continue
      if (step.page.pageIndex === targetPageIndex) {
        return this.#wrapPage(directoryIdText, step.page)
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
  ): Promise<
    | { readonly outcome: 'page'; readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator | undefined }
    | { readonly outcome: 'skip'; readonly validator: DirectoryPageChainValidator | undefined }
    | { readonly outcome: 'retry'; readonly validator: DirectoryPageChainValidator | undefined }
  > {
    const existing = this.#flights.get(directoryIdText)
    if (existing !== undefined) {
      const page = await this.#awaitFlight(directoryIdText, existing, options.signal)
      return { outcome: 'page', page, validator: localValidator }
    }
    const validator = this.#prepareValidator(directoryIdText, targetPageIndex, localValidator)
    if (validator.nextPageIndex > targetPageIndex) {
      return { outcome: 'retry', validator }
    }
    // Speculative prefetch only advances one immediate frontier page; it never
    // rewinds evicted earlier pages in the background.
    if (options.speculative && validator.nextPageIndex !== targetPageIndex) {
      return { outcome: 'skip', validator }
    }
    const page = await this.#runStep(directoryId, directoryIdText, validator, options)
    if (page === undefined) return { outcome: 'skip', validator }
    return { outcome: 'page', page, validator }
  }

  #prepareValidator(
    directoryIdText: string,
    targetPageIndex: number,
    localValidator: DirectoryPageChainValidator | undefined,
  ): DirectoryPageChainValidator {
    const validator = localValidator ??
      this.#cache.getCursorFor(directoryIdText, targetPageIndex) ??
      new DirectoryPageChainValidator({
        syntheticRootId: this.#host.syntheticRootId,
        checkUniqueness: true,
      })
    this.#replayCachedPrefix(directoryIdText, validator, targetPageIndex)
    if (validator.pageCount > 0 && targetPageIndex >= validator.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return validator
  }

  #replayCachedPrefix(
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    targetPageIndex: number,
  ): void {
    while (validator.nextPageIndex <= targetPageIndex && !validator.terminal) {
      const hit = this.#cache.getPage(directoryIdText, validator.nextPageIndex)
      if (hit === undefined) return
      if (validator.generationText !== '' && hit.page.generationText !== validator.generationText) return
      validator.accept(hit.page)
    }
  }

  #wrapPage(directoryIdText: string, page: CatalogPage): BrowsedCatalogPage {
    return Object.freeze({
      page,
      omittedCount: page.terminal ? page.omittedCount : this.#cache.knownOmittedCount(directoryIdText),
    })
  }

  async #runStep(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    validator: DirectoryPageChainValidator,
    options: AdvanceStepOptions,
  ): Promise<CatalogPage | undefined> {
    const slot = this.#acquireSlot(options.speculative)
    if (slot === undefined) return undefined
    const pageIndex = validator.nextPageIndex
    const request: CatalogPageRequest = pageIndex === 0
      ? { directoryId, pageIndex: 0 }
      : { directoryId, generation: validator.generation!, pageIndex }
    const controller = new AbortController()
    const flight: BrowseStepFlight = {
      pageIndex,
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
      slot.release()
      if (this.#flights.get(directoryIdText) === flight) {
        this.#flights.delete(directoryIdText)
      }
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight: BrowseStepFlight = Object.assign(flight, { promise })
    this.#flights.set(directoryIdText, activeFlight)
    return this.#awaitFlight(directoryIdText, activeFlight, options.signal)
  }

  #acquireSlot(speculative: boolean): { readonly release: () => void } | undefined {
    if (speculative) {
      if (this.#host.activeDirectoryLoads() + this.#flights.size >= this.#host.maximumConcurrentLoads) {
        return undefined
      }
      const releaseSlot = this.#host.pageSlots.tryAcquireSpeculative()
      return releaseSlot === undefined ? undefined : { release: releaseSlot }
    }
    if (this.#host.activeDirectoryLoads() + this.#activePrimaryFetches >= this.#host.maximumConcurrentLoads) {
      throw this.#host.clientError('Catalog directory-load budget is exhausted')
    }
    this.#activePrimaryFetches += 1
    const releaseSlot = this.#host.pageSlots.acquirePrimary()
    let released = false
    return {
      release: () => {
        if (released) return
        released = true
        this.#activePrimaryFetches = Math.max(0, this.#activePrimaryFetches - 1)
        releaseSlot()
      },
    }
  }

  async #executeStep(
    directoryIdText: string,
    request: CatalogPageRequest,
    validator: DirectoryPageChainValidator,
    clearFailureOnPage0: boolean,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    try {
      const opened = await this.#host.fetchAndDecodePage(request, signal)
      signal.throwIfAborted()
      const page = this.#unwrapOpenedPage(request, opened)
      this.#acceptPage(validator, page)
      if (!this.#host.isClosed()) {
        this.#cache.recordPage(page, validator)
        if (request.pageIndex === 0 && clearFailureOnPage0) {
          await this.#host.clearSupersededFailure(directoryIdText)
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
    throw this.#host.directoryFailureError(opened.failure)
  }

  #acceptPage(validator: DirectoryPageChainValidator, page: CatalogPage): void {
    validator.accept(page)
  }

  async #handleStepError(directoryIdText: string, error: unknown): Promise<never> {
    if (error instanceof CatalogPageValidationError) {
      this.#cache.delete(directoryIdText)
      return await this.#host.failProtocol(this.#host.clientError(error.message, { cause: error }))
    }
    const violation = this.#host.isProtocolViolation(error)
    if (violation !== undefined) {
      this.#cache.delete(directoryIdText)
      return await this.#host.failProtocol(violation.reason)
    }
    const failure = this.#host.isDirectoryFailure(error)
    if (failure !== undefined) {
      this.#cache.delete(directoryIdText)
      if (!this.#host.isClosed()) {
        await this.#host.persistFailure(directoryIdText, failure, error)
      }
    }
    throw error
  }

  async #awaitFlight(
    directoryIdText: string,
    flight: BrowseStepFlight,
    signal: AbortSignal | undefined,
  ): Promise<CatalogPage> {
    flight.waiters += 1
    try {
      return await awaitWithAbort(flight.promise, signal)
    } finally {
      flight.waiters -= 1
      if (flight.waiters === 0 && this.#flights.get(directoryIdText) === flight) {
        flight.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
      }
    }
  }

  #requireOpen(): void {
    if (this.#host.isClosed()) throw this.#host.clientError('Catalog client is closed')
  }
}

export function awaitWithAbort<T>(promise: Promise<T>, signal: AbortSignal | undefined): Promise<T> {
  if (signal === undefined) return promise
  signal.throwIfAborted()
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    signal.addEventListener('abort', abort, { once: true })
    promise.then(
      (value) => {
        signal.removeEventListener('abort', abort)
        resolve(value)
      },
      (error: unknown) => {
        signal.removeEventListener('abort', abort)
        reject(error)
      },
    )
  })
}
