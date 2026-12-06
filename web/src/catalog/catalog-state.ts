import { CatalogBrowseCache, type CatalogBrowseCacheLimits } from './browse-cache'
import { encodeBase64Url } from '../crypto/bytes'
import {
  CatalogClientError,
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
import {
  CatalogPageValidationError,
  type DirectoryPageChainValidator,
} from './page-validator'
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

/**
 * Synchronous single-share catalog state authority unifying:
 * - Pinned committed transfer storage (`CatalogPageStore`, 256 MiB budget + ownership indexes)
 * - Evictable uncommitted browse cache (`CatalogBrowseCache`, 16 MiB O(1) LRU + parked cursors)
 * - Directory failure authority, per-directory invalidation epochs, and the
 *   suite-02 single-generation invariant.
 */
export class CatalogState {
  readonly descriptor: ShareDescriptor
  readonly store: CatalogPageStore
  readonly browseCache: CatalogBrowseCache
  readonly #now: () => number
  readonly #directoryEpochs = new Map<string, number>()
  readonly #observedGenerations = new Map<string, string>()
  #closed = false

  constructor(options: CatalogStateOptions) {
    this.descriptor = options.descriptor
    this.store = options.store
    this.browseCache = new CatalogBrowseCache(options.browseCacheLimits)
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

  markClosed(): boolean {
    if (this.#closed) return false
    this.#closed = true
    return true
  }

  /**
   * Synchronously peeks a verified page from either committed transfer storage
   * or the uncommitted browse LRU without mutating LRU recency.
   */
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    if (this.#closed) return undefined
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      if (pageIndex >= committed.pageCount) return undefined
      return this.store.loadPage(committed, pageIndex)
    }
    return this.browseCache.peekPage(directoryIdText, pageIndex)
  }

  /** Read-only lookup restricted to the uncommitted browse LRU (for load/scan reuse). */
  peekUncommittedPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    if (this.#closed) return undefined
    return this.browseCache.peekPage(directoryIdText, pageIndex)
  }

  /**
   * Synchronously returns all verified in-memory pages currently cached for a
   * directory (committed transfer storage first, then browse LRU) in ascending
   * pageIndex order without perturbing LRU recency.
   */
  peekPages(directoryIdText: string): readonly CatalogPage[] {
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
    this.recordObservedGeneration(page)
  }

  /** Read-only single-generation check run inside wire flights before caller chain validation. */
  checkSingleGeneration(page: CatalogPage): void {
    if (this.#closed) return
    const directoryIdText = page.directoryIdText
    const committed = this.store.loadDirectory(directoryIdText)
    if (committed !== undefined && committed.generationText !== page.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory switched generation within the same share instance'),
      )
    }
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined && observed !== page.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory switched generation within the same share instance'),
      )
    }
  }

  recordObservedGeneration(page: CatalogPage): void {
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

  publishVerifiedBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
  ): void {
    if (this.#closed) return
    // Committed storage already owns every page for this directory; never
    // re-populate duplicate entries into the uncommitted browse LRU.
    if (this.store.loadDirectory(directoryIdText) !== undefined) return
    // Clear any superseded failure BEFORE mutating browseCache so a store
    // fault leaves failure storage and browse cache atomic.
    if (this.store.loadFailure(directoryIdText) !== undefined) {
      this.store.clearFailure(directoryIdText)
    }
    this.browseCache.recordPage(page, validator)
  }

  commitDirectory(staging: CatalogDirectoryStaging, committed: CommittedDirectory): void {
    staging.commit(committed)
    // Committed storage now owns every page for this generation; drop duplicate
    // uncommitted browse copies and invalidate in-flight browse writes.
    this.invalidateDirectory(committed.directoryIdText)
  }

  recordDirectoryFailure(directoryIdText: string, failure: DirectoryFailure): void {
    if (this.#closed) return
    if (this.store.loadDirectory(directoryIdText) !== undefined) return
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    const cached: CachedDirectoryFailure = Object.freeze({ failure, retryAtMilliseconds })
    this.invalidateDirectory(directoryIdText)
    this.store.storeFailure(cached)
  }

  invalidateDirectory(directoryIdText: string): void {
    this.#directoryEpochs.set(directoryIdText, (this.#directoryEpochs.get(directoryIdText) ?? 0) + 1)
    this.browseCache.delete(directoryIdText)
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

  clearVolatileState(): void {
    this.browseCache.clear()
    this.#directoryEpochs.clear()
    this.#observedGenerations.clear()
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
