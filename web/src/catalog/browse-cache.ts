import { catalogPageMetadataCharge } from './page-store'
import type { DirectoryPageChainValidator } from './page-validator'
import type { CatalogPage } from './records'

export const DEFAULT_BROWSE_CACHE_MAX_DIRS = 64
export const DEFAULT_BROWSE_CACHE_MAX_BYTES = 8 * 1024 * 1024
export const DEFAULT_BROWSE_CACHE_MAX_CURSORS = 4

export interface CatalogBrowseCacheLimits {
  readonly maxDirs?: number
  readonly maxBytes?: number
  readonly maxCursors?: number
}

interface CachedBrowsePage {
  readonly page: CatalogPage
  readonly bytes: number
  touched: number
}

interface ParkedBrowseCursor {
  readonly validator: DirectoryPageChainValidator
  touched: number
}

interface BrowseDirectoryEntry {
  readonly directoryIdText: string
  generationText: string
  pageCount: number
  inPageCache: boolean
  readonly pages: Map<number, CachedBrowsePage>
  bytes: number
  pageTouched: number
  cursor: ParkedBrowseCursor | undefined
}

/**
 * Bounded LRU cache of verified browse pages and O(1) parked forward-only cursors.
 *
 * Kept orthogonal to CatalogPageStore so on-demand browsing never pins half-read
 * directories into the 256 MiB committed transfer budget or prevents oversized
 * directory rollbacks during transfers.
 */
export class CatalogBrowseCache {
  readonly #maxDirs: number
  readonly #maxBytes: number
  readonly #maxCursors: number
  readonly #dirs = new Map<string, BrowseDirectoryEntry>()
  #cachedDirs = 0
  #cachedBytes = 0
  #cursorCount = 0
  #clock = 0

  constructor(limits: CatalogBrowseCacheLimits = {}) {
    this.#maxDirs = requirePositiveLimit(limits.maxDirs ?? DEFAULT_BROWSE_CACHE_MAX_DIRS, 'maxDirs')
    this.#maxBytes = requirePositiveLimit(limits.maxBytes ?? DEFAULT_BROWSE_CACHE_MAX_BYTES, 'maxBytes')
    this.#maxCursors = requirePositiveLimit(limits.maxCursors ?? DEFAULT_BROWSE_CACHE_MAX_CURSORS, 'maxCursors')
  }

  get cachedDirCount(): number {
    return this.#cachedDirs
  }

  get cachedBytes(): number {
    return this.#cachedBytes
  }

  get cursorCount(): number {
    return this.#cursorCount
  }

  getPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || !dir.inPageCache) return undefined
    const cached = dir.pages.get(pageIndex)
    if (cached === undefined) return undefined
    this.#clock += 1
    dir.pageTouched = this.#clock
    cached.touched = this.#clock
    return cached.page
  }

  /** Read-only cache lookup without perturbing LRU recency. */
  peekPage(directoryIdText: string, pageIndex: number): CatalogPage | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || !dir.inPageCache) return undefined
    return dir.pages.get(pageIndex)?.page
  }

  /**
   * Returns all cached pages currently retained for this directory in ascending
   * pageIndex order without perturbing LRU recency.
   */
  cachedPages(directoryIdText: string): readonly CatalogPage[] {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || !dir.inPageCache || dir.pages.size === 0) return Object.freeze([])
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
    return dir === undefined || dir.pageCount === 0 ? undefined : dir.pageCount
  }

  /**
   * Returns an isolated clone of a parked forward cursor only when it can advance
   * directly to targetPage without rewinding (nextPageIndex <= targetPage).
   */
  getCursorFor(directoryIdText: string, targetPage: number): DirectoryPageChainValidator | undefined {
    const dir = this.#dirs.get(directoryIdText)
    const parked = dir?.cursor
    if (parked === undefined || parked.validator.nextPageIndex > targetPage) return undefined
    this.#clock += 1
    parked.touched = this.#clock
    return parked.validator.clone()
  }

  /**
   * Records one verified page and updates the parked cursor frontier.
   * Terminal pages drop the parked cursor immediately so idle cursor slots stay free.
   */
  recordPage(page: CatalogPage, validator: DirectoryPageChainValidator): void {
    const dir = this.#ensureDir(page.directoryIdText)
    if (dir.generationText !== '' && dir.generationText !== page.generationText) {
      this.#clearDirPages(dir)
      this.#clearDirCursor(dir)
    }
    dir.generationText = page.generationText
    dir.pageCount = page.pageCount
    this.#storePage(dir, page)
    this.#updateCursor(dir, validator)
    this.#pruneDir(dir)
  }

  /**
   * Returns any cached contiguous prefix starting at page 0 for loadDirectory
   * handoff so transfer discovery avoids re-fetching pages already verified
   * during browsing.
   */
  contiguousPrefix(directoryIdText: string): readonly CatalogPage[] | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || !dir.inPageCache) return undefined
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
    this.#clearDirCursor(dir)
    this.#dirs.delete(directoryIdText)
  }

  clear(): void {
    this.#dirs.clear()
    this.#cachedDirs = 0
    this.#cachedBytes = 0
    this.#cursorCount = 0
  }

  #ensureDir(directoryIdText: string): BrowseDirectoryEntry {
    let dir = this.#dirs.get(directoryIdText)
    if (dir === undefined) {
      dir = {
        directoryIdText,
        generationText: '',
        pageCount: 0,
        inPageCache: false,
        pages: new Map(),
        bytes: 0,
        pageTouched: 0,
        cursor: undefined,
      }
      this.#dirs.set(directoryIdText, dir)
    }
    return dir
  }

  #storePage(dir: BrowseDirectoryEntry, page: CatalogPage): void {
    const pageBytes = catalogPageMetadataCharge(page)
    if (pageBytes > this.#maxBytes) return
    const existing = dir.pages.get(page.pageIndex)
    if (existing !== undefined) {
      this.#removePageFromDir(dir, page.pageIndex, existing.bytes)
    }
    this.#makeRoomForPage(dir.directoryIdText, pageBytes)
    if (!dir.inPageCache) {
      while (this.#cachedDirs >= this.#maxDirs) {
        if (!this.#evictOldestOtherDir(dir.directoryIdText)) return
      }
    }
    if (this.#cachedBytes + pageBytes > this.#maxBytes) return
    if (!dir.inPageCache) {
      dir.inPageCache = true
      this.#cachedDirs += 1
    }
    this.#clock += 1
    dir.pageTouched = this.#clock
    dir.pages.set(page.pageIndex, { page, bytes: pageBytes, touched: this.#clock })
    dir.bytes += pageBytes
    this.#cachedBytes += pageBytes
  }

  #makeRoomForPage(keepDirectoryIdText: string, pageBytes: number): void {
    // Enforce the byte budget via global page-level LRU rather than clearing an
    // entire sibling directory, so opening a child folder from a wide parent
    // only trims the parent's coldest pages instead of wiping its hot window.
    while (this.#cachedBytes + pageBytes > this.#maxBytes) {
      if (!this.#evictOldestPageGlobal(keepDirectoryIdText)) break
    }
  }

  #updateCursor(dir: BrowseDirectoryEntry, validator: DirectoryPageChainValidator): void {
    if (validator.terminal) {
      this.#clearDirCursor(dir)
      return
    }
    // Preserve a further-advanced cursor while the cache still retains the
    // contiguous prefix [0 .. nextPageIndex - 1] needed to reconstruct this
    // rewind frontier in 0 RTT; once eviction breaks that prefix, park the active
    // frontier so sequential steps never trigger O(N^2) rewinds from page 0.
    if (
      dir.cursor !== undefined &&
      dir.cursor.validator.generationText === validator.generationText &&
      dir.cursor.validator.nextPageIndex > validator.nextPageIndex &&
      this.#hasContiguousPrefix(dir, validator.nextPageIndex)
    ) {
      return
    }
    if (dir.cursor === undefined) {
      while (this.#cursorCount >= this.#maxCursors) {
        if (!this.#evictOldestCursor(dir.directoryIdText)) break
      }
      this.#cursorCount += 1
    }
    this.#clock += 1
    dir.cursor = { validator: validator.clone(), touched: this.#clock }
  }

  #hasContiguousPrefix(dir: BrowseDirectoryEntry, pageCount: number): boolean {
    if (!dir.inPageCache || pageCount <= 0) return false
    for (let index = 0; index < pageCount; index += 1) {
      const cached = dir.pages.get(index)
      if (cached === undefined || cached.page.generationText !== dir.generationText) return false
    }
    return true
  }

  #removePageFromDir(dir: BrowseDirectoryEntry, pageIndex: number, pageBytes: number): void {
    dir.pages.delete(pageIndex)
    dir.bytes -= pageBytes
    this.#cachedBytes -= pageBytes
    if (dir.pages.size === 0 && dir.inPageCache) {
      dir.inPageCache = false
      this.#cachedDirs -= 1
    }
  }

  #clearDirPages(dir: BrowseDirectoryEntry): void {
    if (!dir.inPageCache) {
      dir.pages.clear()
      dir.bytes = 0
      return
    }
    this.#cachedBytes -= dir.bytes
    dir.bytes = 0
    dir.pages.clear()
    dir.inPageCache = false
    this.#cachedDirs -= 1
  }

  #clearDirCursor(dir: BrowseDirectoryEntry): void {
    if (dir.cursor === undefined) return
    dir.cursor = undefined
    this.#cursorCount -= 1
  }

  #evictOldestOtherDir(keepDirectoryIdText: string): boolean {
    let oldest: BrowseDirectoryEntry | undefined
    for (const dir of this.#dirs.values()) {
      if (dir.directoryIdText === keepDirectoryIdText || !dir.inPageCache) continue
      if (oldest === undefined || dir.pageTouched < oldest.pageTouched) {
        oldest = dir
      }
    }
    if (oldest === undefined) return false
    this.#clearDirPages(oldest)
    this.#pruneDir(oldest)
    return true
  }

  #evictOldestPageGlobal(keepDirectoryIdText: string): boolean {
    let oldestDir: BrowseDirectoryEntry | undefined
    let oldestIndex: number | undefined
    let oldestEntry: CachedBrowsePage | undefined
    for (const candidate of this.#dirs.values()) {
      if (!candidate.inPageCache) continue
      for (const [pageIndex, entry] of candidate.pages) {
        if (oldestEntry === undefined || entry.touched < oldestEntry.touched) {
          oldestDir = candidate
          oldestIndex = pageIndex
          oldestEntry = entry
        }
      }
    }
    if (oldestDir === undefined || oldestIndex === undefined || oldestEntry === undefined) {
      return false
    }
    this.#removePageFromDir(oldestDir, oldestIndex, oldestEntry.bytes)
    if (oldestDir.directoryIdText !== keepDirectoryIdText) {
      this.#pruneDir(oldestDir)
    }
    return true
  }

  #evictOldestCursor(keepDirectoryIdText: string): boolean {
    let oldest: BrowseDirectoryEntry | undefined
    for (const dir of this.#dirs.values()) {
      if (dir.directoryIdText === keepDirectoryIdText || dir.cursor === undefined) continue
      if (oldest === undefined || dir.cursor.touched < oldest.cursor!.touched) {
        oldest = dir
      }
    }
    if (oldest === undefined) return false
    this.#clearDirCursor(oldest)
    this.#pruneDir(oldest)
    return true
  }

  #pruneDir(dir: BrowseDirectoryEntry): void {
    if (!dir.inPageCache && dir.cursor === undefined) {
      this.#dirs.delete(dir.directoryIdText)
    }
  }
}

function requirePositiveLimit(value: number, label: string): number {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new RangeError(`Catalog browse cache ${label} must be a positive safe integer`)
  }
  return value
}
