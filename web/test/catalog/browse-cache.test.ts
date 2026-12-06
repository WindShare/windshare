import { describe, expect, it } from 'vitest'

import {
  CatalogBrowseCache,
  catalogBrowsePageCharge,
  DEFAULT_BROWSE_CACHE_MAX_BYTES,
  DEFAULT_BROWSE_CACHE_MAX_CURSORS,
} from '../../src/catalog/browse-cache'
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
  options: { readonly generationText?: string; readonly generationByte?: number; readonly encodedBytes?: number } = {},
): readonly { readonly page: CatalogPage; readonly validator: DirectoryPageChainValidator }[] {
  const generationByte = options.generationByte ?? 1
  const generationText = options.generationText ?? `gen-${generationByte}`
  const encodedBytes = options.encodedBytes ?? 256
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
    commitment[0] = generationByte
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
      entries: [makeEntry(pageIndex + 1, `entry-${String(pageIndex).padStart(4, '0')}.txt`)],
      omittedCount: 0n,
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
      expect(cache.recordPage(step!.page, step!.validator, cache.nextOriginSeq())).toBe(true)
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
    const parentSeq = cache.nextOriginSeq()
    cache.recordPage(p0!.page, p0!.validator, parentSeq)
    cache.recordPage(p1!.page, p1!.validator, parentSeq)
    cache.recordPage(c0!.page, c0!.validator, cache.nextOriginSeq())
    expect(cache.cachedPageCount).toBe(3)
    expect(cache.cachedDirCount).toBe(2)

    // Touch parent#0 via getPage so parent#1 becomes the globally oldest page;
    // read-only peeks on parent#1 must NOT promote it.
    expect(cache.getPage('parent', 0)?.pageIndex).toBe(0)
    expect(cache.peekPage('parent', 1)?.pageIndex).toBe(1)
    expect(cache.cachedPages('parent').map(page => page.pageIndex)).toEqual([0, 1])

    // Inserting child-b evicts only parent#1 while preserving parent#0 and child-a#0.
    cache.recordPage(c1!.page, c1!.validator, cache.nextOriginSeq())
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

    const seqA = cache.nextOriginSeq()
    const seqB = cache.nextOriginSeq()
    cache.recordPage(dirA[0]!.page, dirA[0]!.validator, seqA)
    cache.recordPage(dirB[0]!.page, dirB[0]!.validator, seqB)
    expect(cache.cursorCount).toBe(2)

    // Promote dir-a's cursor via getCursorFor; dir-b becomes the oldest cursor.
    const cursorA = cache.getCursorFor('dir-a', 1)
    expect(cursorA?.validator.nextPageIndex).toBe(1)
    expect(cursorA?.originSeq).toBe(seqA)

    // Parking dir-c evicts dir-b's cursor while retaining dir-a and dir-c.
    const seqC = cache.nextOriginSeq()
    cache.recordPage(dirC[0]!.page, dirC[0]!.validator, seqC)
    expect(cache.cursorCount).toBe(2)
    expect(cache.getCursorFor('dir-a', 1)?.validator.nextPageIndex).toBe(1)
    expect(cache.getCursorFor('dir-b', 1)).toBeUndefined()
    expect(cache.getCursorFor('dir-c', 1)?.validator.nextPageIndex).toBe(1)

    // Reaching the terminal page clears dir-a's cursor immediately.
    cache.recordPage(dirA[1]!.page, dirA[1]!.validator, seqA)
    cache.recordPage(dirA[2]!.page, dirA[2]!.validator, seqA)
    expect(cache.cursorCount).toBe(1)
    expect(cache.getCursorFor('dir-a', 2)).toBeUndefined()
  })

  it('ignores oversized pages without evicting hot pages and resets generation or delete cleanly', () => {
    const [small] = makeChain('small', 1, { encodedBytes: 256 })
    const [large] = makeChain('large', 2, { encodedBytes: 4096 })
    const smallBytes = catalogBrowsePageCharge(small!.page)

    const cache = new CatalogBrowseCache({ maxBytes: smallBytes, maxCursors: DEFAULT_BROWSE_CACHE_MAX_CURSORS })
    const smallSeq1 = cache.nextOriginSeq()
    cache.recordPage(small!.page, small!.validator, smallSeq1)
    cache.recordPage(large!.page, large!.validator, cache.nextOriginSeq())

    // Oversized non-terminal page cannot fit in page cache, leaves small intact, and parks its cursor.
    expect(cache.peekPage('small', 0)?.directoryIdText).toBe('small')
    expect(cache.peekPage('large', 0)).toBeUndefined()
    expect(cache.cachedBytes).toBe(smallBytes)
    expect(cache.cursorCount).toBe(1)
    expect(cache.knownPageCount('large')).toBe(2)

    // Generation switch clears old pages and cursor before recording the new generation.
    const [gen2] = makeChain('small', 1, { generationText: 'gen-2', generationByte: 2, encodedBytes: 256 })
    expect(cache.recordPage(gen2!.page, gen2!.validator, cache.nextOriginSeq())).toBe(true)
    expect(cache.peekPage('small', 0)?.generationText).toBe('gen-2')
    expect(cache.cachedBytes).toBe(smallBytes)

    // Deleting removes both pages and cursors cleanly.
    cache.delete('small')
    cache.delete('large')
    expect(cache.cachedDirCount).toBe(0)
    expect(cache.cachedPageCount).toBe(0)
    expect(cache.cachedBytes).toBe(0)
    expect(cache.cursorCount).toBe(0)
    expect(cache.knownPageCount('large')).toBeUndefined()
  })

  it('guards cross-generation recordPage and retainPage with monotonic originSeq while preserving same-generation rewinds', () => {
    const g1 = makeChain('dir', 3, { generationText: 'gen-1', generationByte: 1, encodedBytes: 256 })
    const g2 = makeChain('dir', 4, { generationText: 'gen-2', generationByte: 2, encodedBytes: 256 })
    const cache = new CatalogBrowseCache()

    const seq1 = cache.nextOriginSeq()
    expect(cache.recordPage(g1[0]!.page, g1[0]!.validator, seq1)).toBe(true)
    expect(cache.recordPage(g1[1]!.page, g1[1]!.validator, seq1)).toBe(true)

    // Same-generation page-0 rewind with a fresher originSeq preserves existing pages
    // and keeps the further-advanced cursor while promoting its originSeq.
    const seqRewind = cache.nextOriginSeq()
    expect(cache.recordPage(g1[0]!.page, g1[0]!.validator, seqRewind)).toBe(true)
    expect(cache.peekPage('dir', 1)?.generationText).toBe('gen-1')
    const promotedCursor = cache.getCursorFor('dir', 2)
    expect(promotedCursor?.validator.nextPageIndex).toBe(2)
    expect(promotedCursor?.originSeq).toBe(seqRewind)

    // Newer generation replaces gen-1 pages and cursor cleanly.
    const seq2 = cache.nextOriginSeq()
    expect(cache.recordPage(g2[0]!.page, g2[0]!.validator, seq2)).toBe(true)
    expect(cache.cachedPages('dir').map(page => `${page.generationText}#${page.pageIndex}`)).toEqual(['gen-2#0'])
    expect(cache.knownPageCount('dir')).toBe(4)
    expect(cache.isStaleGeneration('dir', 'gen-1', seq1)).toBe(true)
    expect(cache.isStaleGeneration('dir', 'gen-1', seqRewind)).toBe(true)
    expect(cache.isStaleGeneration('dir', 'gen-2', seq2)).toBe(false)

    // Late older-generation recordPage and retainPage are ignored without disturbing gen-2.
    expect(cache.recordPage(g1[2]!.page, g1[2]!.validator, seq1)).toBe(false)
    expect(cache.retainPage(g1[2]!.page, seq1)).toBe(false)
    expect(cache.cachedPages('dir').map(page => `${page.generationText}#${page.pageIndex}`)).toEqual(['gen-2#0'])
    expect(cache.knownPageCount('dir')).toBe(4)
    const activeCursor = cache.getCursorFor('dir', 1)
    expect(activeCursor?.validator.generationText).toBe('gen-2')
    expect(activeCursor?.validator.nextPageIndex).toBe(1)
    expect(activeCursor?.originSeq).toBe(seq2)
  })

  it('pins generation freshness across full LRU eviction while retained and prunes cleanly on release', () => {
    const g1 = makeChain('dir', 3, { generationText: 'gen-1', generationByte: 1, encodedBytes: 256 })
    const g2 = makeChain('dir', 3, { generationText: 'gen-2', generationByte: 2, encodedBytes: 256 })
    const other = makeChain('other', 2, { generationText: 'other-1', generationByte: 3, encodedBytes: 256 })
    const pageBytes = catalogBrowsePageCharge(g1[0]!.page)
    const cache = new CatalogBrowseCache({ maxBytes: pageBytes, maxCursors: 1 })

    const seq1 = cache.nextOriginSeq()
    const seq2 = cache.nextOriginSeq()
    const release = cache.retainDirectory('dir')
    expect(cache.recordPage(g2[0]!.page, g2[0]!.validator, seq2)).toBe(true)

    // Evict both page and cursor of dir via another directory while dir stays retained.
    expect(cache.recordPage(other[0]!.page, other[0]!.validator, cache.nextOriginSeq())).toBe(true)
    expect(cache.peekPage('dir', 0)).toBeUndefined()
    expect(cache.getCursorFor('dir', 1)).toBeUndefined()
    expect(cache.knownPageCount('dir')).toBeUndefined()

    // Retained freshness barrier still blocks late gen-1 writeback.
    expect(cache.recordPage(g1[1]!.page, g1[1]!.validator, seq1)).toBe(false)
    expect(cache.retainPage(g1[1]!.page, seq1)).toBe(false)
    expect(cache.peekPage('dir', 1)).toBeUndefined()
    expect(cache.peekPage('other', 0)?.directoryIdText).toBe('other')

    // Releasing prunes the idle metadata cleanly (idempotent even after delete/clear).
    release()
    release()
    expect(cache.isStaleGeneration('dir', 'gen-1', seq1)).toBe(false)
    expect(cache.generationState('dir')).toBeUndefined()
  })

  it('rejects non-positive or non-integer limits and originSeq', () => {
    const [step] = makeChain('dir', 1)
    const cache = new CatalogBrowseCache()
    expect(() => cache.recordPage(step!.page, step!.validator, 0)).toThrow(RangeError)
    expect(() => cache.recordPage(step!.page, step!.validator, -1)).toThrow(RangeError)
    expect(() => cache.retainPage(step!.page, 1.5)).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxBytes: 0 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxBytes: -1 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxCursors: 0 })).toThrow(RangeError)
    expect(() => new CatalogBrowseCache({ maxCursors: 1.5 })).toThrow(RangeError)
  })
})
