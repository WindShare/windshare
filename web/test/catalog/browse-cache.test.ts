import { describe, expect, it } from 'vitest'

import {
  CatalogBrowseCache,
  catalogBrowsePageCharge,
  DEFAULT_BROWSE_CACHE_MAX_BYTES,
  DEFAULT_BROWSE_CACHE_MAX_CURSORS,
} from '../../src/catalog/browse-cache'
import { CatalogProtocolError } from '../../src/catalog/errors'
import { DirectoryPageChainValidator } from '../../src/catalog/page-validator'
import type { CatalogEntry, CatalogPage } from '../../src/catalog/records'

const SYNTHETIC_ROOT_ID = 'root-synthetic-id'

function makeEntry(seed: number, name: string): CatalogEntry {
  const id = new Uint8Array(16)
  id[0] = (seed & 0xff) || 1
  id[1] = (seed >>> 8) & 0xff
  id[2] = 1
  return {
    kind: 'file',
    id,
    idText: `node-${seed}`,
    name,
    expectedSize: 16n,
  }
}

function makeChain(
  directoryIdText: string,
  pageCount: number,
  options: {
    readonly generationText?: string
    readonly generationByte?: number
    readonly encodedBytes?: number
    readonly commitmentSeed?: number
    readonly omittedCount?: bigint
    readonly entryNamePrefix?: string
  } = {},
): readonly { readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator }[] {
  const generationByte = options.generationByte ?? 1
  const generationText = options.generationText ?? `gen-${generationByte}`
  const encodedBytes = options.encodedBytes ?? 256
  const commitmentSeed = options.commitmentSeed ?? generationByte
  const omittedCount = options.omittedCount ?? 0n
  const entryNamePrefix = options.entryNamePrefix ?? 'entry'
  const directoryId = new Uint8Array(16)
  directoryId[0] = 1
  const generation = new Uint8Array(16)
  generation[0] = generationByte
  const shareInstance = new Uint8Array(16)
  shareInstance[0] = 9

  const validator = new DirectoryPageChainValidator({
    syntheticRootId: SYNTHETIC_ROOT_ID,
    checkPageUniqueness: true,
  })
  const steps: { readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator }[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const commitment = new Uint8Array(32)
    commitment[0] = commitmentSeed
    commitment[1] = pageIndex + 1
    const page: CatalogPage = {
      shareInstance,
      directoryId,
      directoryIdText,
      generation,
      generationText,
      pageIndex,
      pageCount,
      terminal: pageIndex + 1 === pageCount,
      previousCommitment,
      entries: [makeEntry(pageIndex + 1, `${entryNamePrefix}-${String(pageIndex).padStart(4, '0')}.txt`)],
      omittedCount,
      objectCommitment: commitment,
      encodedBytes,
    }
    validator.accept(page)
    steps.push({ page, validator: validator.clone() })
    previousCommitment = commitment
  }
  return steps
}

describe('CatalogBrowseCache', () => {
  it('retains hundreds of small directories within the default byte budget without an artificial dir cap', () => {
    const cache = new CatalogBrowseCache()
    const totalDirs = 260
    for (let index = 0; index < totalDirs; index += 1) {
      const dirId = `small-dir-${index}`
      const [step] = makeChain(dirId, 1, { encodedBytes: 512 })
      cache.recordPage(step!.page, step!.validator)
    }

    expect(cache.cachedDirCount).toBe(totalDirs)
    expect(cache.cachedPageCount).toBe(totalDirs)
    expect(cache.cursorCount).toBe(0)
    expect(cache.cachedBytes).toBeLessThan(DEFAULT_BROWSE_CACHE_MAX_BYTES)
    expect(cache.peekPage('small-dir-0', 0)?.directoryIdText).toBe('small-dir-0')
    expect(cache.peekPage(`small-dir-${totalDirs - 1}`, 0)?.directoryIdText).toBe(`small-dir-${totalDirs - 1}`)
  })

  it('evicts globally coldest pages in O(1) while getPage refreshes recency and peek/cachedPages stay read-only', () => {
    const [p0, p1] = makeChain('parent', 2, { encodedBytes: 256 })
    const [c0] = makeChain('child-a', 1, { encodedBytes: 256 })
    const [c1] = makeChain('child-b', 1, { encodedBytes: 256 })
    const pageBytes = catalogBrowsePageCharge(p0!.page)

    const cache = new CatalogBrowseCache({ maxBytes: pageBytes * 3 })
    cache.recordPage(p0!.page, p0!.validator)
    cache.recordPage(p1!.page, p1!.validator)
    cache.recordPage(c0!.page, c0!.validator)
    expect(cache.cachedPageCount).toBe(3)
    expect(cache.cachedDirCount).toBe(2)

    // Touch parent#0 via getPage so parent#1 becomes the globally oldest page;
    // read-only peeks on parent#1 must NOT promote it.
    expect(cache.getPage('parent', 0)?.pageIndex).toBe(0)
    expect(cache.peekPage('parent', 1)?.pageIndex).toBe(1)
    expect(cache.cachedPages('parent').map(page => page.pageIndex)).toEqual([0, 1])

    // Inserting child-b evicts only parent#1 while preserving parent#0 and child-a#0.
    cache.recordPage(c1!.page, c1!.validator)
    expect(cache.cachedPageCount).toBe(3)
    expect(cache.cachedDirCount).toBe(3)
    expect(cache.cachedBytes).toBe(pageBytes * 3)
    expect(cache.peekPage('parent', 0)?.pageIndex).toBe(0)
    expect(cache.peekPage('parent', 1)).toBeUndefined()
    expect(cache.peekPage('child-a', 0)?.pageIndex).toBe(0)
    expect(cache.peekPage('child-b', 0)?.pageIndex).toBe(0)
  })

  it('bounds parked cursors via LRU, promotes recency on getCursorFor, and drops cursors on terminal pages', () => {
    const cache = new CatalogBrowseCache({ maxCursors: 2 })
    const dirA = makeChain('dir-a', 3)
    const dirB = makeChain('dir-b', 3)
    const dirC = makeChain('dir-c', 3)

    cache.recordPage(dirA[0]!.page, dirA[0]!.validator)
    cache.recordPage(dirB[0]!.page, dirB[0]!.validator)
    expect(cache.cursorCount).toBe(2)

    // Promote dir-a's cursor via getCursorFor; dir-b becomes the oldest cursor.
    const cursorA = cache.getCursorFor('dir-a', 1)
    expect(cursorA?.nextPageIndex).toBe(1)

    // Parking dir-c evicts dir-b's cursor while retaining dir-a and dir-c.
    cache.recordPage(dirC[0]!.page, dirC[0]!.validator)
    expect(cache.cursorCount).toBe(2)
    expect(cache.getCursorFor('dir-a', 1)?.nextPageIndex).toBe(1)
    expect(cache.getCursorFor('dir-b', 1)).toBeUndefined()
    expect(cache.getCursorFor('dir-c', 1)?.nextPageIndex).toBe(1)

    // Reaching the terminal page clears dir-a's cursor immediately.
    cache.recordPage(dirA[1]!.page, dirA[1]!.validator)
    cache.recordPage(dirA[2]!.page, dirA[2]!.validator)
    expect(cache.cursorCount).toBe(1)
    expect(cache.getCursorFor('dir-a', 2)).toBeUndefined()

    // A late non-terminal write for an already-complete directory must not resurrect a cursor.
    cache.recordPage(dirA[1]!.page, dirA[1]!.validator)
    expect(cache.cursorCount).toBe(1)
    expect(cache.getCursorFor('dir-a', 2)).toBeUndefined()

    // Filling the final uncached gap of a directory clears its parked cursor immediately.
    cache.recordPage(dirC[2]!.page, dirC[2]!.validator)
    cache.recordPage(dirC[1]!.page, dirC[1]!.validator)
    expect(cache.cursorCount).toBe(0)
    expect(cache.getCursorFor('dir-c', 2)).toBeUndefined()
  })

  it('retains up to DEFAULT_BROWSE_CACHE_MAX_CURSORS multi-page cursors by default before LRU eviction', () => {
    expect(DEFAULT_BROWSE_CACHE_MAX_CURSORS).toBe(64)
    const cache = new CatalogBrowseCache()
    for (let index = 0; index < DEFAULT_BROWSE_CACHE_MAX_CURSORS; index += 1) {
      const [first] = makeChain(`wide-dir-${index}`, 3)
      cache.recordPage(first!.page, first!.validator)
    }

    expect(cache.cursorCount).toBe(DEFAULT_BROWSE_CACHE_MAX_CURSORS)
    expect(cache.getCursorFor('wide-dir-0', 1)?.nextPageIndex).toBe(1)

    // Parking one more cursor evicts the coldest entry (wide-dir-1, since wide-dir-0 was promoted).
    const [overflow] = makeChain('wide-dir-overflow', 3)
    cache.recordPage(overflow!.page, overflow!.validator)
    expect(cache.cursorCount).toBe(DEFAULT_BROWSE_CACHE_MAX_CURSORS)
    expect(cache.getCursorFor('wide-dir-1', 1)).toBeUndefined()
    expect(cache.getCursorFor('wide-dir-0', 1)?.nextPageIndex).toBe(1)
    expect(cache.getCursorFor('wide-dir-overflow', 1)?.nextPageIndex).toBe(1)
  })

  it('stores a verified page without touching parked cursor state when validator is omitted', () => {
    const cache = new CatalogBrowseCache()
    const g1 = makeChain('dir-a', 4, { generationText: 'gen-1', generationByte: 1 })
    const g2 = makeChain('dir-a', 4, { generationText: 'gen-2', generationByte: 2 })

    // Storing k - 1 without a validator caches the page without parking a cursor.
    cache.recordPage(g1[1]!.page)
    expect(cache.peekPage('dir-a', 1)?.pageIndex).toBe(1)
    expect(cache.cursorCount).toBe(0)
    expect(cache.knownPageCount('dir-a')).toBe(4)

    // Parking k with its validator keeps both pages and advances cursor to k + 1.
    cache.recordPage(g1[2]!.page, g1[2]!.validator)
    expect(cache.cachedPages('dir-a').map((page) => page.pageIndex)).toEqual([1, 2])
    expect(cache.getCursorFor('dir-a', 3)?.nextPageIndex).toBe(3)

    // Single-generation immutability still applies when validator is omitted.
    expect(() => cache.recordPage(g2[0]!.page)).toThrow(CatalogProtocolError)
    expect(cache.getCursorFor('dir-a', 3)?.nextPageIndex).toBe(3)
  })

  it('ignores oversized pages without evicting hot pages and deletes cleanly', () => {
    const [small] = makeChain('small', 1, { encodedBytes: 256 })
    const [large] = makeChain('large', 2, { encodedBytes: 4096 })
    const smallBytes = catalogBrowsePageCharge(small!.page)

    const cache = new CatalogBrowseCache({ maxBytes: smallBytes, maxCursors: DEFAULT_BROWSE_CACHE_MAX_CURSORS })
    cache.recordPage(small!.page, small!.validator)
    cache.recordPage(large!.page, large!.validator)

    // Oversized non-terminal page cannot fit in page cache, leaves small intact, and parks its cursor.
    expect(cache.peekPage('small', 0)?.directoryIdText).toBe('small')
    expect(cache.peekPage('large', 0)).toBeUndefined()
    expect(cache.cachedBytes).toBe(smallBytes)
    expect(cache.cursorCount).toBe(1)
    expect(cache.knownPageCount('large')).toBe(2)

    // Deleting removes both pages and cursors cleanly.
    cache.delete('small')
    cache.delete('large')
    expect(cache.cachedDirCount).toBe(0)
    expect(cache.cachedPageCount).toBe(0)
    expect(cache.cachedBytes).toBe(0)
    expect(cache.cursorCount).toBe(0)
    expect(cache.knownPageCount('large')).toBeUndefined()
    expect(cache.knownGeneration('small')).toBeUndefined()
    expect(cache.knownGeneration('large')).toBeUndefined()
  })

  it('reports knownGeneration for cached pages and cursor-only entries without perturbing LRU', () => {
    const [small] = makeChain('small', 1, { generationText: 'gen-small', generationByte: 1, encodedBytes: 256 })
    const [other] = makeChain('other', 1, { generationText: 'gen-other', generationByte: 2, encodedBytes: 256 })
    const [cursorOnly] = makeChain('cursor-only', 2, { generationText: 'gen-cursor', generationByte: 3, encodedBytes: 4096 })
    const [evictor] = makeChain('evictor', 1, { generationText: 'gen-evictor', generationByte: 4, encodedBytes: 256 })
    const smallBytes = catalogBrowsePageCharge(small!.page)

    const cache = new CatalogBrowseCache({ maxBytes: smallBytes * 2, maxCursors: 2 })
    cache.recordPage(small!.page, small!.validator)
    cache.recordPage(other!.page, other!.validator)
    cache.recordPage(cursorOnly!.page, cursorOnly!.validator)

    // Both page-backed and cursor-only directories report their generation.
    expect(cache.knownGeneration('small')).toBe('gen-small')
    expect(cache.knownGeneration('other')).toBe('gen-other')
    expect(cache.knownGeneration('cursor-only')).toBe('gen-cursor')
    expect(cache.peekPage('cursor-only', 0)).toBeUndefined()

    // Reading knownGeneration must stay read-only: inserting evictor still evicts oldest ('small').
    cache.recordPage(evictor!.page, evictor!.validator)
    expect(cache.knownGeneration('small')).toBeUndefined()
    expect(cache.knownGeneration('other')).toBe('gen-other')
    expect(cache.knownGeneration('cursor-only')).toBe('gen-cursor')
    expect(cache.knownGeneration('evictor')).toBe('gen-evictor')

    cache.clear()
    expect(cache.knownGeneration('other')).toBeUndefined()
    expect(cache.knownGeneration('cursor-only')).toBeUndefined()
  })

  it('enforces single-generation immutability while preserving same-generation rewinds', () => {
    const g1 = makeChain('dir', 3, { generationText: 'gen-1', generationByte: 1, encodedBytes: 256 })
    const g2 = makeChain('dir', 4, { generationText: 'gen-2', generationByte: 2, encodedBytes: 256 })
    const cache = new CatalogBrowseCache()

    cache.recordPage(g1[0]!.page, g1[0]!.validator)
    cache.recordPage(g1[1]!.page, g1[1]!.validator)

    // Same-generation page-0 rewind preserves existing pages and keeps the further-advanced cursor.
    cache.recordPage(g1[0]!.page, g1[0]!.validator)
    expect(cache.peekPage('dir', 1)?.generationText).toBe('gen-1')
    expect(cache.getCursorFor('dir', 2)?.nextPageIndex).toBe(2)

    // Any conflicting generation for the same directory is rejected without mutating cached state.
    expect(() => cache.recordPage(g2[0]!.page, g2[0]!.validator)).toThrow(CatalogProtocolError)
    expect(cache.cachedPages('dir').map(page => `${page.generationText}#${page.pageIndex}`)).toEqual([
      'gen-1#0',
      'gen-1#1',
    ])
    expect(cache.knownPageCount('dir')).toBe(3)
    const activeCursor = cache.getCursorFor('dir', 2)
    expect(activeCursor?.generationText).toBe('gen-1')
    expect(activeCursor?.nextPageIndex).toBe(2)
  })

  it('clears redundant parked cursors on terminal or complete directories without perturbing page LRU recency', () => {
    const dirA = makeChain('dir-a', 3, { encodedBytes: 256 })
    const dirB = makeChain('dir-b', 2, { encodedBytes: 256 })
    const [other] = makeChain('other', 1, { encodedBytes: 256 })
    const [evictor] = makeChain('evictor', 1, { encodedBytes: 256 })
    const pageBytes = catalogBrowsePageCharge(dirA[0]!.page)

    // Budget holds 3 pages: dir-a#2 (oldest), dir-a#1, other#0 (newest).
    const cache = new CatalogBrowseCache({ maxBytes: pageBytes * 3 })
    cache.recordPage(dirA[2]!.page)
    cache.recordPage(dirA[1]!.page, dirA[1]!.validator)
    cache.recordPage(other!.page, other!.validator)
    expect(cache.cursorCount).toBe(1)

    // Reaching terminal page 2 clears dir-a's parked cursor without promoting dir-a#2 in page LRU.
    cache.clearCursorIfComplete('dir-a', dirA[2]!.validator)
    expect(cache.cursorCount).toBe(0)
    expect(cache.getCursorFor('dir-a', 2)).toBeUndefined()

    cache.recordPage(evictor!.page, evictor!.validator)
    expect(cache.peekPage('dir-a', 2)).toBeUndefined()
    expect(cache.peekPage('dir-a', 1)?.pageIndex).toBe(1)
    expect(cache.peekPage('other', 0)?.pageIndex).toBe(0)

    // Incomplete directories keep their parked cursor; complete contiguous directories clear it.
    const completeCache = new CatalogBrowseCache()
    completeCache.recordPage(dirB[0]!.page, dirB[0]!.validator)
    completeCache.clearCursorIfComplete('dir-b', dirB[0]!.validator)
    expect(completeCache.cursorCount).toBe(1)

    completeCache.recordPage(dirB[1]!.page)
    expect(completeCache.cursorCount).toBe(0)
  })

  it('rejects same-generation fork splicing, metadata mutation, and cursor boundary mismatches without mutating cache state', () => {
    const forkA = makeChain('dir', 3, {
      generationText: 'gen-1',
      generationByte: 1,
      commitmentSeed: 0x11,
      encodedBytes: 256,
    })
    const forkB = makeChain('dir', 3, {
      generationText: 'gen-1',
      generationByte: 1,
      commitmentSeed: 0x22,
      encodedBytes: 256,
    })
    const mutatedPageCount = makeChain('dir', 1, {
      generationText: 'gen-1',
      generationByte: 1,
      commitmentSeed: 0x33,
      encodedBytes: 256,
    })
    const mutatedOmitted = makeChain('dir', 3, {
      generationText: 'gen-1',
      generationByte: 1,
      commitmentSeed: 0x44,
      omittedCount: 2n,
      encodedBytes: 256,
    })
    const pageBytes = catalogBrowsePageCharge(forkA[0]!.page)
    // Fit 1 page so recording page 1 evicts page 0 while retaining page 1 and cursor@2.
    const cache = new CatalogBrowseCache({ maxBytes: pageBytes, maxCursors: 2 })
    cache.recordPage(forkA[0]!.page, forkA[0]!.validator)
    cache.recordPage(forkA[1]!.page, forkA[1]!.validator)
    expect(cache.peekPage('dir', 0)).toBeUndefined()
    expect(cache.peekPage('dir', 1)?.objectCommitment[0]).toBe(0x11)

    // Rewinding to evicted page 0 with a same-generation fork, mutated pageCount, or mutated omittedCount must fail atomically.
    expect(() => cache.recordPage(forkB[0]!.page, forkB[0]!.validator)).toThrow(CatalogProtocolError)
    expect(() => cache.recordPage(mutatedPageCount[0]!.page, mutatedPageCount[0]!.validator)).toThrow(CatalogProtocolError)
    expect(() => cache.recordPage(mutatedOmitted[0]!.page, mutatedOmitted[0]!.validator)).toThrow(CatalogProtocolError)
    // Same-index commitment mismatch and broken next-page chain against parked cursor@2 must also fail atomically.
    expect(() => cache.recordPage(forkB[1]!.page, forkB[1]!.validator)).toThrow(CatalogProtocolError)
    expect(() => cache.recordPage(forkB[2]!.page, forkB[2]!.validator)).toThrow(CatalogProtocolError)

    // Cache, metadata, and parked cursor remain intact on fork A.
    expect(cache.knownPageCount('dir')).toBe(3)
    expect(cache.peekPage('dir', 0)).toBeUndefined()
    expect(cache.peekPage('dir', 1)?.objectCommitment[0]).toBe(0x11)
    expect(cache.getCursorFor('dir', 2)?.nextPageIndex).toBe(2)

    // Cursor-only directory (page exceeds maxBytes) still pins page0Commitment and cursor boundary.
    const cursorOnlyCache = new CatalogBrowseCache({ maxBytes: 128, maxCursors: 2 })
    cursorOnlyCache.recordPage(forkA[0]!.page, forkA[0]!.validator)
    expect(cursorOnlyCache.peekPage('dir', 0)).toBeUndefined()
    expect(() => cursorOnlyCache.recordPage(forkB[0]!.page, forkB[0]!.validator)).toThrow(CatalogProtocolError)
    expect(() => cursorOnlyCache.recordPage(forkB[1]!.page, forkB[1]!.validator)).toThrow(CatalogProtocolError)
    expect(cursorOnlyCache.getCursorFor('dir', 1)?.nextPageIndex).toBe(1)
  })

  it('rejects non-positive or non-integer limits', () => {
    expect(() => new CatalogBrowseCache({ maxBytes: 0 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxBytes: -1 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxCursors: 0 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxCursors: 1.5 })).toThrow(RangeError)
  })
})
