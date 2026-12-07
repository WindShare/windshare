import {
  CatalogBrowseCache,
  type BrowseDirectoryAnchor,
  type CatalogBrowseCacheLimits,
} from './browse-cache'
import { encodeBase64Url, equalBytes } from '../crypto/bytes'
import {
  CatalogClientError,
  CatalogProtocolError,
  DirectoryFailureError,
} from './errors'
import type {
  CachedDirectoryFailure,
  CatalogDirectoryStaging,
  CatalogPageStore,
  CommittedDirectory,
} from './page-store'
import { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogPage,
  DirectoryFailure,
  ShareDescriptor,
} from './records'

// Bounds the session-scoped directory-generation ledger enforcing suite-02's
// single-generation invariant across browseCache LRU evictions without unbounded growth.
export const DEFAULT_MAX_OBSERVED_DIRECTORY_GENERATIONS = 16_384

const SWITCHED_GENERATION_MESSAGE =
  'Catalog directory switched generation within the same share instance'
const SPLICED_PAGE_CHAIN_MESSAGE =
  'Catalog page chain has a gap or generation splice'

interface ObservedDirectoryGeneration {
  readonly generationText: string
  readonly pageCount: number
  readonly omittedCount: bigint
  page0Commitment: Uint8Array<ArrayBuffer> | undefined
}

export interface CatalogStateOptions {
  readonly descriptor: ShareDescriptor
  readonly store: CatalogPageStore
  readonly now?: () => number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
  readonly maxObservedGenerations?: number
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
 * Narrow collaborator view of `CatalogState` exposed by `CatalogPageFetcher`.
 * Omits fetcher-owned lifecycle and wire-settlement mutators (`markClosed`,
 * `markProtocolFailed`, `closeStorage`, `invalidateAllBrowse`,
 * `recordDirectoryFailure`, `clearSupersededFailure`, `checkSingleGeneration`,
 * `recordObservedGeneration`) so sibling catalog workflows cannot bypass
 * `CatalogPageFetcher` teardown or wire-slot boundaries.
 */
export interface CatalogSharedState {
  readonly descriptor: ShareDescriptor
  readonly closed: boolean
  readonly protocolFailed: boolean
  directoryEpoch(directoryIdText: string): number
  isDirectoryFresh(directoryIdText: string, expectedEpoch: number): boolean
  requireOpen(): void
  committedDirectory(directoryIdText: string): CommittedDirectory | undefined
  nodeOwner(nodeIdText: string): string | undefined
  beginStaging(directoryIdText: string): CatalogDirectoryStaging
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined
  readBrowsePage(directoryIdText: string, pageIndex: number): CatalogPage | undefined
  loadCommittedPage(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): CatalogPage
  cachedBrowsePages(directoryIdText: string): readonly CatalogPage[]
  touchBrowsePage(directoryIdText: string, pageIndex: number): void
  resumeBrowseCursor(
    directoryIdText: string,
    targetPageIndex: number,
    localCursor: DirectoryPageChainValidator | undefined,
  ): ResumedBrowseCursor
  hasCachedFailure(directoryIdText: string): boolean
  checkCachedFailure(directoryIdText: string, explicitRetry: boolean): void
  acceptValidatedPage(validator: DirectoryPageChainValidator, page: CatalogPage): void
  publishVerifiedBrowsePage(
    directoryIdText: string,
    page: CatalogPage,
    options?: PublishBrowsePageOptions,
  ): boolean
  commitDirectory(staging: CatalogDirectoryStaging, committed: CommittedDirectory): void
  stageAuthenticatedPage(
    staging: CatalogDirectoryStaging,
    page: CatalogPage,
    signal: AbortSignal,
  ): void
}

/**
 * Synchronous single-share catalog state authority encapsulating:
 * - Pinned committed transfer storage (`CatalogPageStore`, 256 MiB budget + ownership indexes)
 * - Evictable uncommitted browse cache (`CatalogBrowseCache`, 16 MiB O(1) LRU + parked cursors)
 * - Directory failure authority, per-directory invalidation epochs, and the
 *   suite-02 single-generation invariant.
 */
export class CatalogState implements CatalogSharedState {
  readonly descriptor: ShareDescriptor
  readonly #store: CatalogPageStore
  readonly #browseCache: CatalogBrowseCache
  readonly #now: () => number
  readonly #maxObservedGenerations: number
  #browseInvalidationEpoch = 0
  readonly #directoryEpochs = new Map<string, number>()
  readonly #observedGenerations = new Map<string, ObservedDirectoryGeneration>()
  #closed = false
  #protocolFailed = false
  #protocolFailureReason: unknown

  constructor(options: CatalogStateOptions) {
    const maxObservedGenerations =
      options.maxObservedGenerations ?? DEFAULT_MAX_OBSERVED_DIRECTORY_GENERATIONS
    if (!Number.isSafeInteger(maxObservedGenerations) || maxObservedGenerations <= 0) {
      throw new RangeError('Catalog observed generation limit must be a positive safe integer')
    }
    this.descriptor = options.descriptor
    this.#store = options.store
    this.#browseCache = new CatalogBrowseCache(options.browseCacheLimits)
    this.#now = options.now ?? (() => Date.now())
    this.#maxObservedGenerations = maxObservedGenerations
  }

  get closed(): boolean {
    return this.#closed
  }

  get protocolFailed(): boolean {
    return this.#protocolFailed
  }

  directoryEpoch(directoryIdText: string): number {
    return this.#browseInvalidationEpoch + (this.#directoryEpochs.get(directoryIdText) ?? 0)
  }

  isDirectoryFresh(directoryIdText: string, expectedEpoch: number): boolean {
    return !this.#closed && !this.#protocolFailed && this.directoryEpoch(directoryIdText) === expectedEpoch
  }

  requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
    if (this.#protocolFailed) {
      throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
        cause: this.#protocolFailureReason,
      })
    }
  }

  markClosed(): boolean {
    if (this.#closed) return false
    this.#closed = true
    return true
  }

  /**
   * Transitions this share's catalog state into a terminal protocol-failed
   * state and drops all uncommitted browse cache state so late flight
   * settlements and subsequent reads fail closed instead of repopulating cache.
   */
  markProtocolFailed(reason: unknown): void {
    if (!this.#protocolFailed) {
      this.#protocolFailed = true
      this.#protocolFailureReason = reason
    }
    this.invalidateAllBrowse()
  }

  committedDirectory(directoryIdText: string): CommittedDirectory | undefined {
    if (this.#closed || this.#protocolFailed) return undefined
    return this.#store.loadDirectory(directoryIdText)
  }

  nodeOwner(nodeIdText: string): string | undefined {
    this.requireOpen()
    return this.#store.nodeOwner(nodeIdText)
  }

  beginStaging(directoryIdText: string): CatalogDirectoryStaging {
    this.requireOpen()
    return this.#store.begin(directoryIdText)
  }

  /**
   * Silent read-only probe across committed transfer storage and the evictable
   * browse LRU. Never mutates LRU recency and returns `undefined` when closed,
   * protocol-failed, or out of range.
   */
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    if (this.#closed || this.#protocolFailed) return undefined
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
    if (cached !== undefined) {
      this.#touchObservedGeneration(
        directoryIdText,
        this.#browseCache.knownAnchor(directoryIdText) ?? anchorFromPage(cached),
      )
      return cached
    }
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
    if (this.#closed || this.#protocolFailed) return Object.freeze([])
    return this.#browseCache.cachedPages(directoryIdText)
  }

  /** Refreshes browse LRU recency for an already-cached uncommitted page. */
  touchBrowsePage(directoryIdText: string, pageIndex: number): void {
    if (this.#closed || this.#protocolFailed) return
    const cached = this.#browseCache.getPage(directoryIdText, pageIndex)
    if (cached !== undefined) {
      this.#touchObservedGeneration(
        directoryIdText,
        this.#browseCache.knownAnchor(directoryIdText) ?? anchorFromPage(cached),
      )
    }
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
    const parkedFromCache = reusableLocal === undefined
      ? this.#browseCache.getCursorFor(directoryIdText, targetPageIndex)
      : undefined
    const validator = reusableLocal ?? parkedFromCache ?? new DirectoryPageChainValidator({
      syntheticRootId: this.descriptor.syntheticRootId,
      checkPageUniqueness: true,
    })
    let hitBrowseCache = parkedFromCache !== undefined
    while (validator.nextPageIndex <= targetPageIndex && !validator.terminal) {
      const cached = this.#browseCache.getPage(directoryIdText, validator.nextPageIndex)
      if (cached === undefined) break
      hitBrowseCache = true
      validator.accept(cached)
      if (cached.pageIndex === targetPageIndex) {
        this.#touchObservedGeneration(
          directoryIdText,
          this.#browseCache.knownAnchor(directoryIdText) ?? anchorFromPage(cached),
        )
        return { validator, replayedTarget: cached }
      }
    }
    if (hitBrowseCache) {
      const anchor = this.#browseCache.knownAnchor(directoryIdText) ?? anchorFromValidator(validator)
      if (anchor !== undefined) {
        this.#touchObservedGeneration(directoryIdText, anchor)
      }
    }
    if (validator.pageCount > 0 && targetPageIndex >= validator.pageCount) {
      throw new RangeError('Catalog page index is outside the directory')
    }
    return { validator }
  }

  hasCachedFailure(directoryIdText: string): boolean {
    if (this.#closed || this.#protocolFailed) return false
    return this.#store.loadFailure(directoryIdText) !== undefined
  }

  checkCachedFailure(directoryIdText: string, explicitRetry: boolean): void {
    const cached = this.#store.loadFailure(directoryIdText)
    if (cached !== undefined) this.#admitRetry(cached, explicitRetry)
  }

  clearSupersededFailure(directoryIdText: string, expectedEpoch?: number): void {
    if (this.#closed || this.#protocolFailed) return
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
    validator.accept(page)
    this.recordObservedGeneration(page)
  }

  /**
   * Enforces single-generation consistency and records the directory's
   * authenticated generation in the bounded post-eviction ledger when still
   * open and not yet committed.
   */
  recordObservedGeneration(page: CatalogPage): void {
    if (this.#closed) return
    this.checkSingleGeneration(page)
    if (this.#protocolFailed || this.#store.loadDirectory(page.directoryIdText) !== undefined) return
    this.#touchObservedGeneration(page.directoryIdText, anchorFromPage(page))
  }

  /**
   * Read-only single-generation and same-generation consistency check run
   * inside wire flights before caller chain validation. Verifies against
   * committed storage, live browse-cache entries (pages, metadata, page-0
   * anchor, neighbor linkage, and parked cursors), and the bounded
   * post-eviction generation ledger so `#observedGenerations` evictions can
   * never split-brain from `browseCache`.
   */
  checkSingleGeneration(page: CatalogPage): void {
    if (this.#closed) return
    const directoryIdText = page.directoryIdText
    const committed = this.#store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      this.#assertMatchesCommitted(committed, page)
    }
    this.#browseCache.assertPageConsistent(page)
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined) {
      assertAnchorMatchesPage(observed, page)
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
    if (this.#closed || this.#protocolFailed) return false
    if (options.expectedEpoch !== undefined && this.directoryEpoch(directoryIdText) !== options.expectedEpoch) {
      return false
    }
    // Committed storage already owns every page for this directory; never
    // re-populate duplicate entries into the uncommitted browse LRU.
    if (this.#store.loadDirectory(directoryIdText) !== undefined) return true
    // Validate same-generation cache/cursor invariants BEFORE skip-if-cached or
    // failure clearing so protocol violations leave store and cache atomic.
    this.#browseCache.assertPageConsistent(page, options.validator)
    if (options.skipIfCached && this.#browseCache.peekPage(directoryIdText, page.pageIndex) !== undefined) {
      this.#browseCache.clearCursorIfComplete(directoryIdText, options.validator)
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
    this.requireOpen()
    staging.commit(committed)
    // Committed storage now owns every page for this generation; drop duplicate
    // uncommitted browse copies and invalidate in-flight browse writes.
    this.#invalidateDirectory(committed.directoryIdText)
    // Committed storage pins this directory's generation until close; releasing
    // its post-eviction ledger slot leaves room for uncommitted directories.
    this.#observedGenerations.delete(committed.directoryIdText)
  }

  recordDirectoryFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
    expectedEpoch?: number,
  ): void {
    if (this.#closed || this.#protocolFailed) return
    if (expectedEpoch !== undefined && this.directoryEpoch(directoryIdText) !== expectedEpoch) return
    if (this.#store.loadDirectory(directoryIdText) !== undefined) return
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    const cached: CachedDirectoryFailure = Object.freeze({ failure, retryAtMilliseconds })
    this.#invalidateDirectory(directoryIdText)
    this.#store.storeFailure(cached)
  }

  #invalidateDirectory(directoryIdText: string): void {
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
    this.requireOpen()
    staging.stage(page)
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

  #assertMatchesCommitted(committed: CommittedDirectory, page: CatalogPage): void {
    if (committed.generationText !== page.generationText) {
      throw new CatalogProtocolError(SWITCHED_GENERATION_MESSAGE)
    }
    if (committed.pageCount !== page.pageCount || committed.omittedCount !== page.omittedCount) {
      throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
    }
    if (page.terminal && !equalBytes(committed.terminalCommitment, page.objectCommitment)) {
      throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
    }
    const storedPage = this.#store.loadPage(committed, page.pageIndex)
    if (storedPage !== undefined && !equalBytes(storedPage.objectCommitment, page.objectCommitment)) {
      throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
    }
  }

  /**
   * Refreshes LRU recency (or re-anchors an entry evicted while still retained
   * in `browseCache`) so hot browsed directories stay in `#observedGenerations`
   * even after eventual browse-cache eviction.
   */
  #touchObservedGeneration(directoryIdText: string, anchor: BrowseDirectoryAnchor): void {
    if (this.#closed || anchor.generationText === '') return
    const observed = this.#observedGenerations.get(directoryIdText)
    if (observed !== undefined) {
      assertAnchorMatchesAnchor(observed, anchor)
      if (observed.page0Commitment === undefined && anchor.page0Commitment !== undefined) {
        observed.page0Commitment = anchor.page0Commitment.slice()
      }
      this.#observedGenerations.delete(directoryIdText)
      this.#observedGenerations.set(directoryIdText, observed)
      return
    }
    if (this.#observedGenerations.size >= this.#maxObservedGenerations) {
      const oldest = this.#observedGenerations.keys().next().value
      if (oldest !== undefined) this.#observedGenerations.delete(oldest)
    }
    this.#observedGenerations.set(directoryIdText, {
      generationText: anchor.generationText,
      pageCount: anchor.pageCount,
      omittedCount: anchor.omittedCount,
      page0Commitment: anchor.page0Commitment?.slice(),
    })
  }
}

function anchorFromPage(page: CatalogPage): BrowseDirectoryAnchor {
  return {
    generationText: page.generationText,
    pageCount: page.pageCount,
    omittedCount: page.omittedCount,
    page0Commitment: page.pageIndex === 0 ? page.objectCommitment.slice() : undefined,
  }
}

function anchorFromValidator(
  validator: DirectoryPageChainValidator,
): BrowseDirectoryAnchor | undefined {
  if (validator.generationText === '' || validator.pageCount <= 0 || validator.omittedCount === undefined) {
    return undefined
  }
  return {
    generationText: validator.generationText,
    pageCount: validator.pageCount,
    omittedCount: validator.omittedCount,
    page0Commitment: undefined,
  }
}

function assertAnchorMatchesPage(expected: BrowseDirectoryAnchor, page: CatalogPage): void {
  if (expected.generationText !== page.generationText) {
    throw new CatalogProtocolError(SWITCHED_GENERATION_MESSAGE)
  }
  if (expected.pageCount !== page.pageCount || expected.omittedCount !== page.omittedCount) {
    throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
  }
  if (
    page.pageIndex === 0 &&
    expected.page0Commitment !== undefined &&
    !equalBytes(expected.page0Commitment, page.objectCommitment)
  ) {
    throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
  }
}

function assertAnchorMatchesAnchor(
  expected: BrowseDirectoryAnchor,
  actual: BrowseDirectoryAnchor,
): void {
  if (expected.generationText !== actual.generationText) {
    throw new CatalogProtocolError(SWITCHED_GENERATION_MESSAGE)
  }
  if (expected.pageCount !== actual.pageCount || expected.omittedCount !== actual.omittedCount) {
    throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
  }
  if (
    expected.page0Commitment !== undefined &&
    actual.page0Commitment !== undefined &&
    !equalBytes(expected.page0Commitment, actual.page0Commitment)
  ) {
    throw new CatalogProtocolError(SPLICED_PAGE_CHAIN_MESSAGE)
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
