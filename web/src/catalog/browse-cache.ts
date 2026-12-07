import { CatalogProtocolError } from './errors'
import type { DirectoryPageChainValidator } from './page-validator'
import {
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogPage,
} from './records'

export const DEFAULT_BROWSE_CACHE_MAX_BYTES = 16 * 1024 * 1024
// Parked cursors hold O(1) chain state (~hundreds of bytes), so keeping up to
// 64 avoids evicting multi-page directory frontiers across deep or sibling walks.
export const DEFAULT_BROWSE_CACHE_MAX_CURSORS = 64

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

interface CachedBrowsePage {
  readonly key: string
  readonly dir: BrowseDirectoryEntry
  readonly page: CatalogPage
  readonly bytes: number
}

interface BrowseDirectoryEntry {
  readonly directoryIdText: string
  generationText: string
  pageCount: number
  readonly pages: Map<number, CachedBrowsePage>
  bytes: number
}

/**
 * O(1) bounded LRU tier for uncommitted verified browse pages and parked
 * forward-only cursors.
 *
 * Kept at a separate 16 MiB evictable budget from committed transfer storage
 * (256 MiB pinned with ownership indexes) so on-demand browsing never pins
 * half-read directories into the transfer budget or disrupts oversized
 * directory rollback isolation.
 */
export class CatalogBrowseCache {
  readonly #maxBytes: number
  readonly #maxCursors: number
  readonly #dirs = new Map<string, BrowseDirectoryEntry>()
  /** Insertion-ordered global page LRU: oldest entry sits at the Map head. */
  readonly #pageLru = new Map<string, CachedBrowsePage>()
  /** Insertion-ordered parked cursor LRU keyed by directoryIdText: oldest sits at the Map head. */
  readonly #cursorLru = new Map<string, DirectoryPageChainValidator>()
  #cachedDirs = 0
  #cachedBytes = 0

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
   * Returns the authenticated generation currently pinned by any retained page
   * or parked cursor for `directoryIdText` without perturbing LRU recency.
   */
  knownGeneration(directoryIdText: string): string | undefined {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined || dir.generationText === '') return undefined
    if (dir.pages.size === 0 && !this.#cursorLru.has(directoryIdText)) return undefined
    return dir.generationText
  }

  /**
   * Returns an isolated clone of a parked forward cursor only when it can
   * advance directly to targetPage without rewinding (`nextPageIndex <= targetPage`).
   */
  getCursorFor(directoryIdText: string, targetPage: number): DirectoryPageChainValidator | undefined {
    const parked = this.#cursorLru.get(directoryIdText)
    if (parked === undefined || parked.nextPageIndex > targetPage) return undefined
    this.#touchCursor(directoryIdText, parked)
    return parked.clone()
  }

  /**
   * Records one verified page and optionally updates the parked cursor frontier.
   * Passing `validator` advances/parks the forward cursor (and drops it on
   * terminal pages); omitting `validator` stores only the verified page without
   * disturbing cursor state (e.g., retaining immediate predecessor page `k - 1`).
   */
  recordPage(page: CatalogPage, validator?: DirectoryPageChainValidator): void {
    const dir = this.#prepareDirForPage(page)
    this.#storePage(dir, page)
    if (validator !== undefined) {
      this.#updateCursor(dir, validator)
    } else if (this.#hasContiguousPrefix(dir, dir.pageCount)) {
      this.#clearDirCursor(dir.directoryIdText)
    }
    this.#pruneDir(dir)
  }

  /**
   * Drops a redundant parked cursor when the directory has reached its terminal
   * page or already holds all pages contiguously, without perturbing page LRU recency.
   */
  clearCursorIfComplete(
    directoryIdText: string,
    validator?: DirectoryPageChainValidator,
  ): void {
    const dir = this.#dirs.get(directoryIdText)
    if (dir === undefined) return
    if (validator?.terminal || this.#hasContiguousPrefix(dir, dir.pageCount)) {
      this.#clearDirCursor(directoryIdText)
      this.#pruneDir(dir)
    }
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
        pageCount: 0,
        pages: new Map(),
        bytes: 0,
      }
      this.#dirs.set(directoryIdText, dir)
    }
    return dir
  }

  #prepareDirForPage(page: CatalogPage): BrowseDirectoryEntry {
    const existing = this.#dirs.get(page.directoryIdText)
    // Defensive container invariant: `BrowseDirectoryEntry.pages` is keyed only
    // by `pageIndex` (without generation), so reject cross-generation writes
    // directly here even though `CatalogState` also enforces the share-wide rule.
    if (
      existing !== undefined &&
      existing.generationText !== '' &&
      existing.generationText !== page.generationText
    ) {
      throw new CatalogProtocolError(
        'Catalog directory switched generation within the same share instance',
      )
    }
    const dir = existing ?? this.#ensureDir(page.directoryIdText)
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
    // Once every page of the directory is cached (or the chain reaches its
    // terminal page), no forward continuation cursor is needed; clearing eagerly
    // keeps idle cursor slots free even if an earlier concurrent write settles late.
    if (validator.terminal || this.#hasContiguousPrefix(dir, dir.pageCount)) {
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
      existing.generationText === validator.generationText &&
      existing.nextPageIndex > validator.nextPageIndex &&
      this.#hasContiguousPrefix(dir, validator.nextPageIndex)
    ) {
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
    this.#touchCursor(dir.directoryIdText, validator.clone())
  }

  #hasContiguousPrefix(dir: BrowseDirectoryEntry, pageCount: number): boolean {
    if (pageCount <= 0 || dir.pages.size < pageCount) return false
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

  #touchCursor(directoryIdText: string, cursor: DirectoryPageChainValidator): void {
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
    if (dir.pages.size === 0 && !this.#cursorLru.has(dir.directoryIdText)) {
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
