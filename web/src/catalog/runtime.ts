import { CatalogBrowseCache, type CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
import {
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
import {
  CatalogPageSlotPool,
  PrimaryAdmissionPool,
  type PrimaryAdmissionPriority,
} from './page-pipeline'
import {
  CatalogPageStoreError,
  type CachedDirectoryFailure,
  type CatalogDirectoryStaging,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import {
  CatalogPageValidationError,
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

export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

// Bounds the session-scoped directory-generation ledger enforcing suite-02's
// single-generation invariant across browseCache LRU evictions without unbounded growth.
const MAX_OBSERVED_DIRECTORY_GENERATIONS = 16_384

export interface CatalogRuntimeOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly now?: () => number
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
}

/**
 * Shared low-level runtime for both full-directory commits (`CatalogClient`)
 * and on-demand page browsing (`CatalogBrowseCoordinator`). Owns transport
 * decoding, starvation-free primary/speculative concurrency admission, and
 * synchronous single-share state coordination across committed storage,
 * bounded browse LRU cache, and directory failure authority.
 */
export class CatalogClientRuntime {
  readonly descriptor: ShareDescriptor
  readonly store: CatalogPageStore
  readonly browseCache: CatalogBrowseCache
  readonly pageSlots: CatalogPageSlotPool
  readonly maximumConcurrentLoads: number
  readonly #primaryBudget: PrimaryAdmissionPool
  readonly #operations: CatalogOperationClient
  readonly #now: () => number
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  readonly #directoryEpochs = new Map<string, number>()
  readonly #observedGenerations = new Map<string, string>()
  #closed = false

  constructor(options: CatalogRuntimeOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    this.descriptor = options.descriptor
    this.store = options.store
    this.browseCache = new CatalogBrowseCache(options.browseCacheLimits)
    this.maximumConcurrentLoads = maximum
    this.#primaryBudget = new PrimaryAdmissionPool(maximum)
    this.pageSlots = new CatalogPageSlotPool(maximum)
    this.#operations = options.operations
    this.#now = options.now ?? (() => Date.now())
  }

  get closed(): boolean {
    return this.#closed
  }

  directoryEpoch(directoryIdText: string): number {
    return this.#directoryEpochs.get(directoryIdText) ?? 0
  }

  requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  /** Reserves one primary directory-level concurrency unit, queuing fairly when full. */
  async acquirePrimaryBudget(
    priority: PrimaryAdmissionPriority,
    signal: AbortSignal,
  ): Promise<() => void> {
    this.requireOpen()
    signal.throwIfAborted()
    const release = await this.#primaryBudget.acquire(priority, signal)
    if (this.#closed || signal.aborted) {
      release()
      signal.throwIfAborted()
      this.requireOpen()
    }
    return release
  }

  /** Reserves both an interactive primary budget unit and a primary page slot (for browsePage). */
  async acquirePrimaryPageFetch(signal: AbortSignal): Promise<() => void> {
    const releaseBudget = await this.acquirePrimaryBudget('interactive', signal)
    const releaseSlot = this.pageSlots.acquirePrimary()
    let released = false
    return () => {
      if (released) return
      released = true
      releaseSlot()
      releaseBudget()
    }
  }

  /** Non-blocking speculative reservation that yields whenever primary or pipeline traffic is busy. */
  tryAcquireSpeculativePageFetch(activeSpeculativeFetches: number): (() => void) | undefined {
    if (
      this.#closed ||
      this.#primaryBudget.hasWaiters ||
      this.#primaryBudget.active + activeSpeculativeFetches >= this.maximumConcurrentLoads
    ) {
      return undefined
    }
    return this.pageSlots.tryAcquireSpeculative()
  }

  /**
   * Synchronously peeks an in-memory verified page from either committed transfer
   * storage or the browse LRU without mutating LRU recency.
   */
  peekCachedPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    if (this.#closed) return undefined
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      if (pageIndex >= committed.pageCount) return undefined
      return this.store.loadPage(committed, pageIndex)
    }
    return this.browseCache.peekPage(directoryIdText, pageIndex)
  }

  /**
   * Synchronously returns all verified in-memory pages currently cached for a
   * directory (committed transfer storage first, then browse LRU) in ascending
   * pageIndex order without perturbing LRU recency.
   */
  peekCachedPages(directoryIdText: string): readonly CatalogPage[] {
    if (this.#closed) return Object.freeze([])
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      const pages: CatalogPage[] = []
      for (let pageIndex = 0; pageIndex < committed.pageCount; pageIndex += 1) {
        const page = this.store.loadPage(committed, pageIndex)
        if (page !== undefined) pages.push(page)
      }
      return Object.freeze(pages)
    }
    return this.browseCache.cachedPages(directoryIdText)
  }

  /** Refreshes browse LRU recency for an already-cached uncommitted page. */
  touchCachedPage(directoryIdText: string, pageIndex: number): void {
    if (this.#closed || this.store.loadDirectory(directoryIdText) !== undefined) return
    this.browseCache.touchPage(directoryIdText, pageIndex)
  }

  /**
   * Synchronously reads a cached page (committed store first, then browse LRU
   * with recency touch) or throws RangeError when pageIndex exceeds known bounds.
   */
  readCachedPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    this.requireOpen()
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      return this.loadCommittedPage(committed, pageIndex)
    }
    const cached = this.browseCache.getPage(directoryIdText, pageIndex)
    if (cached !== undefined) return cached
    const knownCount = this.browseCache.knownPageCount(directoryIdText)
    if (knownCount !== undefined && pageIndex >= knownCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return undefined
  }

  tryLoadCommittedPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    this.requireOpen()
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed === undefined) return undefined
    return this.loadCommittedPage(committed, pageIndex)
  }

  loadCommittedPage(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): CatalogPage {
    this.requireOpen()
    signal?.throwIfAborted()
    if (!Number.isSafeInteger(pageIndex) || pageIndex < 0 || pageIndex >= directory.pageCount) {
      throw new RangeError('Catalog page index is outside the committed directory')
    }
    const page = this.store.loadPage(directory, pageIndex)
    if (page === undefined) {
      throw new CatalogClientError('Committed catalog directory is missing a page')
    }
    return page
  }

  checkCachedFailure(directoryIdText: string, explicitRetry: boolean): void {
    const cached = this.store.loadFailure(directoryIdText)
    if (cached !== undefined) this.admitRetry(cached, explicitRetry)
  }

  admitRetry(cached: CachedDirectoryFailure, explicitRetry: boolean): void {
    if (
      !cached.failure.retryable ||
      !explicitRetry ||
      cached.retryAtMilliseconds === null ||
      this.#now() < cached.retryAtMilliseconds
    ) {
      throw new DirectoryFailureError(cached.failure)
    }
  }

  cachedFailure(failure: DirectoryFailure): CachedDirectoryFailure {
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    return Object.freeze({ failure, retryAtMilliseconds })
  }

  clearSupersededFailure(directoryIdText: string): void {
    if (this.#closed) return
    if (
      this.store.loadDirectory(directoryIdText) === undefined &&
      this.store.loadFailure(directoryIdText) !== undefined
    ) {
      this.store.clearFailure(directoryIdText)
    }
  }

  /**
   * Validates a page against its chain validator and enforces the suite-02
   * single-generation invariant for `(ShareInstance, DirectoryID)`.
   */
  acceptValidatedPage(validator: DirectoryPageChainValidator, page: CatalogPage): void {
    try {
      validator.accept(page)
    } catch (error) {
      if (error instanceof CatalogPageValidationError) {
        throw new CatalogProtocolViolation(new CatalogClientError(error.message, { cause: error }))
      }
      throw error
    }
    this.assertSingleGeneration(page)
  }

  /**
   * Enforces that each directory maps to at most one immutable DirectoryGeneration
   * within a ShareInstance (suite-02 forbids unadvertised in-place generation refreshes).
   */
  assertSingleGeneration(page: CatalogPage): void {
    if (this.#closed) return
    const directoryIdText = page.directoryIdText
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined && committed.generationText !== page.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory switched generation within the same share instance'),
      )
    }
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined) {
      if (observed !== page.generationText) {
        throw new CatalogProtocolViolation(
          new CatalogClientError('Catalog directory switched generation within the same share instance'),
        )
      }
      this.#observedGenerations.delete(directoryIdText)
      this.#observedGenerations.set(directoryIdText, observed)
      return
    }
    if (this.#observedGenerations.size >= MAX_OBSERVED_DIRECTORY_GENERATIONS) {
      const oldest = this.#observedGenerations.keys().next().value
      if (oldest !== undefined) this.#observedGenerations.delete(oldest)
    }
    this.#observedGenerations.set(directoryIdText, page.generationText)
  }

  publishVerifiedBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
  ): void {
    if (!this.#prepareBrowseCachePublish(directoryIdText)) return
    this.browseCache.recordPage(page, validator)
  }

  /**
   * Selectively retains one verified page (for example, a matched ancestor page
   * found during a background scan) without updating parked browse cursors.
   */
  retainVerifiedBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
  ): void {
    if (!this.#prepareBrowseCachePublish(directoryIdText)) return
    this.browseCache.retainPage(page)
  }

  #prepareBrowseCachePublish(directoryIdText: string): boolean {
    if (this.#closed) return false
    // Committed storage already owns every page for this directory; never
    // re-populate duplicate entries into the browse LRU.
    if (this.store.loadDirectory(directoryIdText) !== undefined) return false
    // Clear any superseded failure BEFORE mutating browseCache so a store
    // fault leaves failure storage and browse cache atomic.
    if (this.store.loadFailure(directoryIdText) !== undefined) {
      this.store.clearFailure(directoryIdText)
    }
    return true
  }

  commitDirectory(staging: CatalogDirectoryStaging, committed: CommittedDirectory): void {
    staging.commit(committed)
    // Committed storage now owns every page for this generation; drop duplicate
    // browse copies and invalidate any in-flight browse steps for this directory.
    this.invalidateDirectory(committed.directoryIdText)
  }

  recordDirectoryFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
  ): void {
    if (this.#closed) return
    if (this.store.loadDirectory(directoryIdText) !== undefined) return
    const cached = this.cachedFailure(failure)
    this.invalidateDirectory(directoryIdText)
    this.store.storeFailure(cached)
  }

  invalidateDirectory(directoryIdText: string): void {
    this.#directoryEpochs.set(directoryIdText, (this.#directoryEpochs.get(directoryIdText) ?? 0) + 1)
    this.browseCache.delete(directoryIdText)
  }

  async fetchAndDecodePage(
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
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog payload exceeded its spool admission'),
      )
    }
    try {
      const opened = await decodeCatalogPayload(payload, this.descriptor, request)
      signal.throwIfAborted()
      return opened
    } catch (error) {
      signal.throwIfAborted()
      if (error instanceof CborError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
  }

  stageAuthenticatedPage(
    staging: CatalogDirectoryStaging,
    page: CatalogPage,
    signal: AbortSignal,
  ): void {
    try {
      staging.stage(page)
    } catch (error) {
      if (
        error instanceof CatalogPageStoreError &&
        error.kind === 'authenticated-ownership'
      ) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
    signal.throwIfAborted()
  }

  async failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  beginClose(reason: unknown): boolean {
    if (this.#closed) return false
    this.#closed = true
    this.#progressListeners.clear()
    this.#primaryBudget.close(reason)
    return true
  }

  finishClose(pending: readonly Promise<unknown>[]): void {
    this.browseCache.clear()
    this.#directoryEpochs.clear()
    this.#observedGenerations.clear()
    if (pending.length === 0) {
      this.store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary.
    // Keep storage alive until its eventual completion observes cancellation and
    // removes staged authority; closing the store first would make cleanup fail.
    Promise.allSettled(pending)
      .then(() => this.store.close())
      .catch(() => undefined)
  }

  #publishScanProgress(progress: CatalogScanProgress): void {
    for (const listener of this.#progressListeners) {
      try {
        // Typed arrays remain mutable even inside a frozen object. Each listener
        // receives fresh identities so one UI consumer cannot corrupt another,
        // and listener failures never become authenticated protocol failures.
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

export function identityText(value: Uint8Array, label: string): string {
  if (value.byteLength !== 16 || !value.some((item) => item !== 0)) {
    throw new TypeError(`${label} must be a nonzero 16-byte identity`)
  }
  return encodeBase64Url(value)
}

export function requireNonNegativePageIndex(pageIndex: number): void {
  if (!Number.isSafeInteger(pageIndex) || pageIndex < 0) {
    throw new RangeError('Catalog page index must be a non-negative safe integer')
  }
}
