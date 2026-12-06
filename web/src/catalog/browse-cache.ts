import type { DirectoryPageChainValidator } from './page-validator'
import {
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogPage,
} from './records'

export const DEFAULT_BROWSE_CACHE_MAX_BYTES = 16 * 1024 * 1024
export const DEFAULT_BROWSE_CACHE_MAX_CURSORS = 4

// Estimates decoded CatalogPage JS heap usage (page object, fixed identity
// typed arrays, per-entry records/timestamps, and UTF-16 name strings) without
// CatalogPageStore's cross-page node/name ownership index overhead.
const BROWSE_PAGE_BASE_BYTES = 1024
const BROWSE_ENTRY_BASE_BYTES = 320
const BROWSE_ENCODED_BYTES_MULTIPLIER = 2

export function catalogBrowsePageCharge(page: CatalogPage): number {
  if (
    !Number.isSafeInteger(page.encodedBytes) ||
    page.encodedBytes <= 0 ||
    page.encodedBytes > MAX_CATALOG_PAYLOAD_BYTES ||
    page.entries.length > CATALOG_PAGE_ENTRIES
  ) {
    throw new RangeError('Catalog browse page has an invalid memory footprint')
  }
  return BROWSE_PAGE_BASE_BYTES +
    page.entries.length * BROWSE_ENTRY_BASE_BYTES +
    page.encodedBytes * BROWSE_ENCODED_BYTES_MULTIPLIER
}

export interface CatalogBrowseCacheLimits {
  readonly maxBytes?: number
  readonly maxCursors?: number
}

export interface ParkedBrowseCursor {
  readonly validator: DirectoryPageChainValidator
  readonly originSeq: number
}

export interface CatalogBrowseGenerationState {
  readonly generationText: string
  readonly originSeq: number
}

interface StoredBrowseCursor {
  readonly validator: DirectoryPageChainValidator
  originSeq: number
}

interface CachedBrowsePage {
  readonly key: string
  readonly dir: BrowseDirectoryEntry
  readonly page: CatalogPage
  readonly bytes: number
}

interface BrowseDirectoryEntry {
  readonly directoryIdText: string
  generationText: string
  generationOriginSeq: number
  pageCount: number
  readonly pages: Map<number, CachedBrowsePage>
  bytes: number
  activeBrowses: number
}

/**
 * O(1) bounded LRU cache of verified browse pages and parked forward-only cursors.
 *
 * Kept orthogonal to CatalogPageStore so on-demand browsing never pins half-read
 * directories into the 256 MiB committed transfer budget or prevents oversized
 * directory rollbacks during transfers.
 *
 * Memory is bounded solely by `maxBytes` via global page-level LRU (every cached
 * page carries a positive base charge, which also bounds directory count without
 * an artificial directory cap that would evict small folders while byte budget
 * remains unused) alongside `maxCursors` for parked forward validators.
 */
export class CatalogBrowseCache {
  readonly #maxBytes: number
  readonly #maxCursors: number
  readonly #dirs = new Map<string, BrowseDirectoryEntry>()
  /** Insertion-ordered global page LRU: oldest entry sits at the Map head. */
  readonly #pageLru = new Map<string, CachedBrowsePage>()
  /** Insertion-ordered parked cursor LRU keyed by directoryIdText: oldest sits at the Map head. */
  readonly #cursorLru = new Map<string, StoredBrowseCursor>()
  #cachedDirs = 0
  #cachedBytes = 0
  #originSeq = 0

  constructor(limits: CatalogBrowseCacheLimits = {}) {
    this.#maxBytes = requirePositiveLimit(limits.maxBytes ?? DEFAULT_BROWSE_CACHE_MAX_BYTES, 'maxBytes')
    this.#maxCursors = requirePositiveLimit(limits.maxCursors ?? DEFAULT_BROWSE_CACHE_MAX_CURSORS, 'maxCursors')
  }

  get cachedDirCount(): number {
    return this.#cachedDirs
  }

  get cachedPageCount(): number {
    return this.#pageLru.size
  }

  get cachedBytes(): number {
    return this.#cachedBytes
  }

  get cursorCount(): number {
    return this.#cursorLru.size
  }

  getPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    const dir = this.#dirs.get(directoryIdText)
    const cached = dir?.pages.get(pageIndex)
    if (cached === undefined) return undefined
    this.#touchPage(cached)
    return cached.page
  }

  /**
   * Reads a cached page together with its directory's monotonic generation
   * observation sequence so cached-prefix replay inherits the original
   * generation freshness instead of outranking a newer live page-0 open.
   */
  getPageWithOrigin(
    directoryIdText: string,
    pageIndex: number,
  ): { readonly page: CatalogPage; readonly originSeq: number } | undefined {
    const dir = this.#dirs.get(directoryIdText)
    const cached = dir?.pages.get(pageIndex)
    if (dir === undefined || cached === undefined) return undefined
    this.#touchPage(cached)
    return { page: cached.page, originSeq: dir.generationOriginSeq }
  }

  /** Read-only page lookup with generation originSeq without perturbing LRU recency. */
  peekPageWithOrigin(
    directoryIdText: string,
    pageIndex: number,
  ): { readonly page: CatalogPage; readonly originSeq: number } | undefined {
    const dir = this.#dirs.get(directoryIdText)
    const cached = dir?.pages.get(pageIndex)
    if (dir === undefined || cached === undefined) return undefined
    return { page: cached.page, originSeq: dir.generationOriginSeq }
  }

  /** Allocates the next monotonic local sequence for a fresh remote page-0 open. */
  nextOriginSeq(): number {
    this.#originSeq += 1
    return this.#originSeq
  }

  /**
   * Pins a directory's generation freshness metadata while a browse or scan
   * operation is active so LRU eviction of pages and cursors cannot drop the
   * monotonic `generationOriginSeq` barrier before a slower older flight settles.
   */
  retainDirectory(directoryIdText: string): () => void {
    const dir = this.#ensureDir(directoryIdText)
    dir.activeBrowses += 1
    let released = false
    return () => {
      if (released) return
      released = true
      if (this.#dirs.get(directoryIdText) !== dir) return
      dir.activeBrowses = Math.max(0, dir.activeBrowses - 1)
      this.#pruneDir(dir)
    }
  }

  generationState(directoryIdText: string): CatalogBrowseGenerationState | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.generationText === '') return undefined
    return { generationText: dir.generationText, originSeq: dir.generationOriginSeq }
  }

  /**
   * Returns true when a newer remote observation has already switched this
   * directory to a different generation than `(generationText, originSeq)`.
   */
  isStaleGeneration(directoryIdText: string, generationText: string, originSeq: number): boolean {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.generationText === '') return false
    if (generationText !== '' && dir.generationText === generationText) return false
    return originSeq < dir.generationOriginSeq
  }

  /** Refreshes LRU recency for an already-cached page without modifying storage. */
  touchPage(directoryIdText: string, pageIndex: number): void {
    const cached = this.#dirs.get(directoryIdText)?.pages.get(pageIndex)
    if (cached !== undefined) {
      this.#touchPage(cached)
    }
  }

  /** Read-only cache lookup without perturbing LRU recency. */
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    return this.#dirs.get(directoryIdText)?.pages.get(pageIndex)?.page
  }

  /**
   * Returns all cached pages currently retained for this directory in ascending
   * pageIndex order without perturbing LRU recency.
   */
  cachedPages(directoryIdText: string): readonly CatalogPage[] {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.pages.size === 0) return Object.freeze([])
    const indices = [...dir.pages.keys()].sort((left, right) => left - right)
    const pages: CatalogPage[] = []
    for (const index of indices) {
      const entry = dir.pages.get(index)
      if (entry !== undefined && entry.page.generationText === dir.generationText) {
        pages.push(entry.page)
      }
    }
    return Object.freeze(pages)
  }

  knownPageCount(directoryIdText: string): number | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.pageCount === 0) return undefined
    if (dir.pages.size === 0 && !this.#cursorLru.has(directoryIdText)) return undefined
    return dir.pageCount
  }

  /**
   * Returns an isolated clone of a parked forward cursor and its origin sequence
   * only when it can advance directly to targetPage without rewinding
   * (`nextPageIndex <= targetPage`).
   */
  getCursorFor(directoryIdText: string, targetPage: number): ParkedBrowseCursor | undefined {
    const parked = this.#cursorLru.get(directoryIdText)
    if (parked === undefined || parked.validator.nextPageIndex > targetPage) return undefined
    this.#touchCursor(directoryIdText, parked)
    return { validator: parked.validator.clone(), originSeq: parked.originSeq }
  }

  /**
   * Records one verified page and updates the parked cursor frontier.
   * Ignores late cross-generation responses whose `originSeq` predates the
   * directory's active generation so concurrent old flights cannot clobber a
   * fresher generation cache. Terminal pages drop the parked cursor immediately
   * so idle cursor slots stay free.
   */
  recordPage(
    page: CatalogPage,
    validator: DirectoryPageChainValidator,
    originSeq: number,
  ): boolean {
    const dir = this.#prepareDirForPage(page, originSeq)
    if (dir === undefined) return false
    this.#storePage(dir, page)
    this.#updateCursor(dir, validator)
    this.#pruneDir(dir)
    return true
  }

  /**
   * Retains one verified page in the browse LRU without disturbing parked
   * forward cursors (unless a fresher `originSeq` switches generation). An
   * already-cached same-generation page refreshes recency in O(1) without eviction.
   */
  retainPage(page: CatalogPage, originSeq: number): boolean {
    const dir = this.#prepareDirForPage(page, originSeq)
    if (dir === undefined) return false
    const existing = dir.pages.get(page.pageIndex)
    if (existing !== undefined && existing.page.generationText === page.generationText) {
      this.#touchPage(existing)
      return true
    }
    this.#storePage(dir, page)
    this.#pruneDir(dir)
    return true
  }

  /**
   * Returns any cached contiguous prefix starting at page 0 for loadDirectory
   * handoff so transfer discovery avoids re-fetching pages already verified
   * during browsing.
   */
  contiguousPrefix(directoryIdText: string): readonly CatalogPage[] | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.pages.size === 0) return undefined
    const prefix: CatalogPage[] = []
    for (let index = 0; index < dir.pageCount; index += 1) {
      const cached = dir.pages.get(index)
      if (cached === undefined || cached.page.generationText !== dir.generationText) break
      prefix.push(cached.page)
    }
    return prefix.length > 0 ? prefix : undefined
  }

  delete(directoryIdText: string): void {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined) return
    this.#clearDirPages(dir)
    this.#clearDirCursor(directoryIdText)
    this.#dirs.delete(directoryIdText)
  }

  clear(): void {
    this.#dirs.clear()
    this.#pageLru.clear()
    this.#cursorLru.clear()
    this.#cachedDirs = 0
    this.#cachedBytes = 0
  }

  #ensureDir(directoryIdText: string): BrowseDirectoryEntry {
    let dir = this.#dirs.get(directoryIdText)
    if (dir === undefined) {
      dir = {
        directoryIdText,
        generationText: '',
        generationOriginSeq: 0,
        pageCount: 0,
        pages: new Map(),
        bytes: 0,
        activeBrowses: 0,
      }
      this.#dirs.set(directoryIdText, dir)
    }
    return dir
  }

  #prepareDirForPage(page: CatalogPage, originSeq: number): BrowseDirectoryEntry | undefined {
    requirePositiveLimit(originSeq, 'originSeq')
    const existing = this.#dirs.get(page.directoryIdText)
    const genChanged =
      existing !== undefined &&
      existing.generationText !== '' &&
      existing.generationText !== page.generationText
    if (genChanged && originSeq < existing.generationOriginSeq) {
      return undefined
    }
    const dir = existing ?? this.#ensureDir(page.directoryIdText)
    if (genChanged) {
      this.#clearDirPages(dir)
      this.#clearDirCursor(dir.directoryIdText)
      dir.generationOriginSeq = originSeq
    } else if (originSeq > dir.generationOriginSeq) {
      dir.generationOriginSeq = originSeq
    }
    dir.generationText = page.generationText
    dir.pageCount = page.pageCount
    return dir
  }

  #storePage(dir: BrowseDirectoryEntry, page: CatalogPage): void {
    const pageBytes = catalogBrowsePageCharge(page)
    if (pageBytes > this.#maxBytes) return
    const existing = dir.pages.get(page.pageIndex)
    if (existing !== undefined) {
      this.#removePage(existing)
    }
    this.#makeRoomForPage(dir, pageBytes)
    if (this.#cachedBytes + pageBytes > this.#maxBytes) return
    if (dir.pages.size === 0) {
      this.#cachedDirs += 1
    }
    const entry: CachedBrowsePage = {
      key: pageLruKey(dir.directoryIdText, page.pageIndex),
      dir,
      page,
      bytes: pageBytes,
    }
    dir.pages.set(page.pageIndex, entry)
    this.#pageLru.set(entry.key, entry)
    dir.bytes += pageBytes
    this.#cachedBytes += pageBytes
  }

  #makeRoomForPage(keepDir: BrowseDirectoryEntry, pageBytes: number): void {
    // Enforce the byte budget via O(1) global page-level LRU rather than clearing
    // entire sibling directories, so opening a child folder from a wide parent
    // only trims the coldest pages instead of wiping hot windows.
    while (this.#cachedBytes + pageBytes > this.#maxBytes) {
      const oldest = this.#pageLru.values().next().value
      if (oldest === undefined) break
      this.#removePage(oldest)
      if (oldest.dir !== keepDir) {
        this.#pruneDir(oldest.dir)
      }
    }
  }

  #updateCursor(dir: BrowseDirectoryEntry, validator: DirectoryPageChainValidator): void {
    if (validator.terminal) {
      this.#clearDirCursor(dir.directoryIdText)
      return
    }
    const existing = this.#cursorLru.get(dir.directoryIdText)
    // Preserve a further-advanced cursor while the cache still retains the
    // contiguous prefix [0 .. nextPageIndex - 1] needed to reconstruct this
    // rewind frontier in 0 RTT; once eviction breaks that prefix, park the active
    // frontier so sequential steps never trigger O(N^2) rewinds from page 0.
    if (
      existing !== undefined &&
      existing.validator.generationText === validator.generationText &&
      existing.validator.nextPageIndex > validator.nextPageIndex &&
      this.#hasContiguousPrefix(dir, validator.nextPageIndex)
    ) {
      if (dir.generationOriginSeq > existing.originSeq) {
        existing.originSeq = dir.generationOriginSeq
      }
      return
    }
    if (existing === undefined) {
      while (this.#cursorLru.size >= this.#maxCursors) {
        const oldestDirId = this.#cursorLru.keys().next().value
        if (oldestDirId === undefined) break
        this.#cursorLru.delete(oldestDirId)
        const oldestDir = this.#dirs.get(oldestDirId)
        if (oldestDir !== undefined) {
          this.#pruneDir(oldestDir)
        }
      }
    }
    this.#touchCursor(dir.directoryIdText, {
      validator: validator.clone(),
      originSeq: dir.generationOriginSeq,
    })
  }

  #hasContiguousPrefix(dir: BrowseDirectoryEntry, pageCount: number): boolean {
    if (dir.pages.size === 0 || pageCount <= 0) return false
    for (let index = 0; index < pageCount; index += 1) {
      const cached = dir.pages.get(index)
      if (cached === undefined || cached.page.generationText !== dir.generationText) return false
    }
    return true
  }

  #touchPage(entry: CachedBrowsePage): void {
    this.#pageLru.delete(entry.key)
    this.#pageLru.set(entry.key, entry)
  }

  #touchCursor(directoryIdText: string, cursor: StoredBrowseCursor): void {
    this.#cursorLru.delete(directoryIdText)
    this.#cursorLru.set(directoryIdText, cursor)
  }

  #removePage(entry: CachedBrowsePage): void {
    if (!entry.dir.pages.delete(entry.page.pageIndex)) return
    this.#pageLru.delete(entry.key)
    entry.dir.bytes -= entry.bytes
    this.#cachedBytes -= entry.bytes
    if (entry.dir.pages.size === 0) {
      this.#cachedDirs -= 1
    }
  }

  #clearDirPages(dir: BrowseDirectoryEntry): void {
    if (dir.pages.size === 0) {
      dir.bytes = 0
      return
    }
    for (const entry of dir.pages.values()) {
      this.#pageLru.delete(entry.key)
    }
    this.#cachedBytes -= dir.bytes
    dir.bytes = 0
    dir.pages.clear()
    this.#cachedDirs -= 1
  }

  #clearDirCursor(directoryIdText: string): void {
    this.#cursorLru.delete(directoryIdText)
  }

  #pruneDir(dir: BrowseDirectoryEntry): void {
    if (dir.activeBrowses === 0 && dir.pages.size === 0 && !this.#cursorLru.has(dir.directoryIdText)) {
      this.#dirs.delete(dir.directoryIdText)
    }
  }
}

function pageLruKey(directoryIdText: string, pageIndex: number): string {
  return `${directoryIdText}#${pageIndex}`
}

function requirePositiveLimit(value: number, label: string): number {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new RangeError(`Catalog browse cache ${label} must be a positive safe integer`)
  }
  return value
}
