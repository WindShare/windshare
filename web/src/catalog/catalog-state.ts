import { CatalogBrowseCache, type CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import { ProtocolViolationError } from '../protocol/error'
import {
  CatalogClientError,
  CatalogProtocolError,
  CatalogProtocolViolation,
  DirectoryFailureError,
} from './errors'
import {
  CatalogPageStoreError,
  type CachedDirectoryFailure,
  type CatalogDirectoryStaging,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogPage,
  DirectoryFailure,
  ShareDescriptor,
} from './records'

// Bounds the session-scoped directory-generation ledger enforcing suite-02's
// single-generation invariant across browseCache LRU evictions without unbounded growth.
const MAX_OBSERVED_DIRECTORY_GENERATIONS = 16_384

export interface CatalogStateOptions {
  readonly descriptor: ShareDescriptor
  readonly store: CatalogPageStore
  readonly now?: () => number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
}

export interface PublishBrowsePageOptions {
  readonly validator?: DirectoryPageChainValidator
  readonly expectedEpoch?: number
  readonly skipIfCached?: boolean
}

export interface ResumedBrowseCursor {
  readonly validator: DirectoryPageChainValidator
  readonly replayedTarget?: CatalogPage
}

/**
 * Synchronous single-share catalog state authority encapsulating:
 * - Pinned committed transfer storage (`CatalogPageStore`, 256 MiB budget + ownership indexes)
 * - Evictable uncommitted browse cache (`CatalogBrowseCache`, 16 MiB O(1) LRU + parked cursors)
 * - Directory failure authority, per-directory invalidation epochs, and the
 *   suite-02 single-generation invariant.
 */
export class CatalogState {
  readonly descriptor: ShareDescriptor
  readonly #store: CatalogPageStore
  readonly #browseCache: CatalogBrowseCache
  readonly #now: () => number
  #browseInvalidationEpoch = 0
  readonly #directoryEpochs = new Map<string, number>()
  readonly #observedGenerations = new Map<string, string>()
  #closed = false

  constructor(options: CatalogStateOptions) {
    this.descriptor = options.descriptor
    this.#store = options.store
    this.#browseCache = new CatalogBrowseCache(options.browseCacheLimits)
    this.#now = options.now ?? (() => Date.now())
  }

  get closed(): boolean {
    return this.#closed
  }

  directoryEpoch(directoryIdText: string): number {
    return this.#browseInvalidationEpoch + (this.#directoryEpochs.get(directoryIdText) ?? 0)
  }

  isDirectoryFresh(directoryIdText: string, expectedEpoch: number): boolean {
    return !this.#closed && this.directoryEpoch(directoryIdText) === expectedEpoch
  }

  requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
  }

  markClosed(): boolean {
    if (this.#closed) return false
    this.#closed = true
    return true
  }

  committedDirectory(directoryIdText: string): CommittedDirectory | undefined {
    if (this.#closed) return undefined
    return this.#store.loadDirectory(directoryIdText)
  }

  beginStaging(directoryIdText: string): CatalogDirectoryStaging {
    this.requireOpen()
    return this.#store.begin(directoryIdText)
  }

  /**
   * Silent read-only probe across committed transfer storage and the evictable
   * browse LRU. Never mutates LRU recency and returns `undefined` when closed
   * or out of range.
   */
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    if (this.#closed) return undefined
    const committed = this.#store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      if (pageIndex >= committed.pageCount) return undefined
      return this.#store.loadPage(committed, pageIndex)
    }
    return this.#browseCache.peekPage(directoryIdText, pageIndex)
  }

  /**
   * Interactive browse read across committed storage and the browse LRU
   * (touching LRU recency on hit), throwing `RangeError` when `pageIndex`
   * exceeds known directory bounds.
   */
  readBrowsePage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    this.requireOpen()
    const committed = this.#store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      return this.loadCommittedPage(committed, pageIndex)
    }
    const cached = this.#browseCache.getPage(directoryIdText, pageIndex)
    if (cached !== undefined) return cached
    const knownCount = this.#browseCache.knownPageCount(directoryIdText)
    if (knownCount !== undefined && pageIndex >= knownCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return undefined
  }

  /**
   * Indexed page read against an already-committed directory handle.
   */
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
    const page = this.#store.loadPage(directory, pageIndex)
    if (page === undefined) {
      throw new CatalogClientError('Committed catalog directory is missing a page')
    }
    return page
  }

  /** Returns sparse ascending uncommitted pages in the browse LRU without touching recency. */
  cachedBrowsePages(directoryIdText: string): readonly CatalogPage[] {
    if (this.#closed) return Object.freeze([])
    return this.#browseCache.cachedPages(directoryIdText)
  }

  /** Refreshes browse LRU recency for an already-cached uncommitted page. */
  touchBrowsePage(directoryIdText: string, pageIndex: number): void {
    if (this.#closed) return
    this.#browseCache.getPage(directoryIdText, pageIndex)
  }

  /**
   * Resumes a parked forward cursor (or starts a fresh chain validator) and
   * replays any contiguous cached browse pages up to `targetPageIndex`.
   */
  resumeBrowseCursor(
    directoryIdText: string,
    targetPageIndex: number,
    localCursor: DirectoryPageChainValidator | undefined,
  ): ResumedBrowseCursor {
    // Never retain an overshot cursor across loop iterations; if a previously
    // cached target page was evicted concurrently, rewind cleanly from the cache.
    const reusableLocal = localCursor !== undefined && localCursor.nextPageIndex <= targetPageIndex
      ? localCursor
      : undefined
    const parked = reusableLocal ?? this.#browseCache.getCursorFor(directoryIdText, targetPageIndex)
    const validator = parked ?? new DirectoryPageChainValidator({
      syntheticRootId: this.descriptor.syntheticRootId,
      checkPageUniqueness: true,
    })
    while (validator.nextPageIndex <= targetPageIndex && !validator.terminal) {
      const cached = this.#browseCache.getPage(directoryIdText, validator.nextPageIndex)
      if (cached === undefined) break
      validator.accept(cached)
      if (cached.pageIndex === targetPageIndex) {
        return { validator, replayedTarget: cached }
      }
    }
    if (validator.pageCount > 0 && targetPageIndex >= validator.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return { validator }
  }

  hasCachedFailure(directoryIdText: string): boolean {
    if (this.#closed) return false
    return this.#store.loadFailure(directoryIdText) !== undefined
  }

  checkCachedFailure(directoryIdText: string, explicitRetry: boolean): void {
    const cached = this.#store.loadFailure(directoryIdText)
    if (cached !== undefined) this.#admitRetry(cached, explicitRetry)
  }

  clearSupersededFailure(directoryIdText: string, expectedEpoch?: number): void {
    if (this.#closed) return
    if (expectedEpoch !== undefined && this.directoryEpoch(directoryIdText) !== expectedEpoch) return
    if (
      this.#store.loadDirectory(directoryIdText) === undefined &&
      this.#store.loadFailure(directoryIdText) !== undefined
    ) {
      this.#store.clearFailure(directoryIdText)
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
      if (error instanceof ProtocolViolationError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
    this.#recordObservedGeneration(page)
  }

  /** Read-only single-generation check run inside wire flights before caller chain validation. */
  checkSingleGeneration(page: CatalogPage): void {
    if (this.#closed) return
    const directoryIdText = page.directoryIdText
    const committed = this.#store.loadDirectory(directoryIdText)
    if (committed !== undefined && committed.generationText !== page.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogProtocolError('Catalog directory switched generation within the same share instance'),
      )
    }
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined && observed !== page.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogProtocolError('Catalog directory switched generation within the same share instance'),
      )
    }
  }

  /**
   * Publishes a verified page into the uncommitted browse LRU when still fresh
   * (matching `expectedEpoch` if supplied). Returns `false` when the client is
   * closed or the directory epoch was invalidated concurrently.
   */
  publishVerifiedBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
    options: PublishBrowsePageOptions = {},
  ): boolean {
    if (this.#closed) return false
    if (options.expectedEpoch !== undefined && this.directoryEpoch(directoryIdText) !== options.expectedEpoch) {
      return false
    }
    // Committed storage already owns every page for this directory; never
    // re-populate duplicate entries into the uncommitted browse LRU.
    if (this.#store.loadDirectory(directoryIdText) !== undefined) return true
    if (options.skipIfCached && this.#browseCache.peekPage(directoryIdText, page.pageIndex) !== undefined) {
      return true
    }
    // Clear any superseded failure BEFORE mutating browseCache so a store
    // fault leaves failure storage and browse cache atomic.
    if (this.#store.loadFailure(directoryIdText) !== undefined) {
      this.#store.clearFailure(directoryIdText)
    }
    this.#browseCache.recordPage(page, options.validator)
    return true
  }

  commitDirectory(staging: CatalogDirectoryStaging, committed: CommittedDirectory): void {
    staging.commit(committed)
    // Committed storage now owns every page for this generation; drop duplicate
    // uncommitted browse copies and invalidate in-flight browse writes.
    this.invalidateDirectory(committed.directoryIdText)
  }

  recordDirectoryFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
    expectedEpoch?: number,
  ): void {
    if (this.#closed) return
    if (expectedEpoch !== undefined && this.directoryEpoch(directoryIdText) !== expectedEpoch) return
    if (this.#store.loadDirectory(directoryIdText) !== undefined) return
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    const cached: CachedDirectoryFailure = Object.freeze({ failure, retryAtMilliseconds })
    this.invalidateDirectory(directoryIdText)
    this.#store.storeFailure(cached)
  }

  invalidateDirectory(directoryIdText: string): void {
    this.#directoryEpochs.set(directoryIdText, (this.#directoryEpochs.get(directoryIdText) ?? 0) + 1)
    this.#browseCache.delete(directoryIdText)
  }

  /**
   * Drops all uncommitted browse pages and parked cursors across the share and
   * advances every directory's freshness epoch so in-flight browse/scan writes
   * cannot repopulate cached pages after a share-wide protocol violation.
   */
  invalidateAllBrowse(): void {
    this.#browseInvalidationEpoch += 1
    this.#browseCache.clear()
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

  closeStorage(pending: readonly Promise<unknown>[]): void {
    this.#browseCache.clear()
    this.#browseInvalidationEpoch = 0
    this.#directoryEpochs.clear()
    this.#observedGenerations.clear()
    if (pending.length === 0) {
      this.#store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary.
    // Keep storage alive until its eventual completion observes cancellation and
    // removes staged authority; closing the store first would make cleanup fail.
    Promise.allSettled(pending)
      .then(() => this.#store.close())
      .catch(() => undefined)
  }

  #admitRetry(cached: CachedDirectoryFailure, explicitRetry: boolean): void {
    if (
      !cached.failure.retryable ||
      !explicitRetry ||
      cached.retryAtMilliseconds === null ||
      this.#now() < cached.retryAtMilliseconds
    ) {
      throw new DirectoryFailureError(cached.failure)
    }
  }

  #recordObservedGeneration(page: CatalogPage): void {
    if (this.#closed) return
    this.checkSingleGeneration(page)
    const directoryIdText = page.directoryIdText
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined) {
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
