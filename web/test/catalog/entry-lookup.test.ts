import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it, vi } from 'vitest'

import { JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { findReplacementFile, ReplacementFileNotFoundError } from '../../src/application/browser-share/source-replacement'
import type { RetainedTaskSnapshot } from '../../src/application/receive/contracts'
import {
  CatalogClient,
  CatalogClientError,
  DirectoryFailureError,
} from '../../src/catalog/client'
import {
  findCommittedEntry,
  findEntryInSortedPage,
  lookupCachedEntry,
  pagePassedEntryName,
} from '../../src/catalog/entry-lookup'
import {
  MemoryCatalogPageStore,
  type CommittedDirectory,
} from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage } from '../../src/catalog/records'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { initialReceiveState, transitionReceiveState, type SourceRevisionFailure } from '../../src/transfer/state'
import {
  cachedPageIndicesViaSession,
  createSignedCatalogFixture,
  peekCachedPageViaSession,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from './signed-catalog-fixture'

interface Deferred<T> {
  readonly promise: Promise<T>
  readonly resolve: (value: T) => void
  readonly reject: (reason?: unknown) => void
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function syntheticPage(
  pageIndex: number,
  pageCount: number,
  names: readonly string[],
): CatalogPage {
  const dirId = signedCatalogIdentity(0x10)
  const genId = signedCatalogIdentity(0x20)
  const entries: CatalogEntry[] = names.map((name, idx) => ({
    kind: 'file',
    id: signedCatalogIdentity(0x40 + pageIndex * 16 + idx),
    idText: `entry-${pageIndex}-${idx}`,
    name,
    expectedSize: 10n,
  }))
  return Object.freeze({
    shareInstance: signedCatalogIdentity(0x01),
    directoryId: dirId,
    directoryIdText: encodeBase64Url(dirId),
    generation: genId,
    generationText: encodeBase64Url(genId),
    pageIndex,
    pageCount,
    terminal: pageIndex === pageCount - 1,
    previousCommitment: new Uint8Array(32),
    entries: Object.freeze(entries),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 128,
  })
}

async function sealPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageEntries: ReadonlyArray<ReadonlyArray<{
    readonly kind: 'file' | 'directory'
    readonly id: Uint8Array<ArrayBuffer>
    readonly name: string
    readonly expectedSize?: bigint
  }>>,
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const pageCount = pageEntries.length
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount: 0n,
      entries: pageEntries[pageIndex]!.map((entry) =>
        entry.kind === 'directory'
          ? { kind: 'directory' as const, id: entry.id, name: entry.name }
          : { kind: 'file' as const, id: entry.id, name: entry.name, expectedSize: entry.expectedSize ?? 64n },
      ),
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

async function sealNumberedFilePages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  seedBase: number,
): Promise<readonly SealedCatalogPage[]> {
  return sealPages(
    fixture,
    directoryId,
    generation,
    Array.from({ length: pageCount }, (_, pageIndex) => [{
      kind: 'file' as const,
      id: signedCatalogIdentity(seedBase + pageIndex),
      name: `item-${String(pageIndex).padStart(2, '0')}.bin`,
      expectedSize: BigInt((pageIndex + 1) * 100),
    }]),
  )
}

function encodeDirectoryFailure(
  shareInstance: Uint8Array<ArrayBuffer>,
  directoryId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
  options: { readonly retryable: boolean; readonly retryAfterMs?: bigint },
): Uint8Array<ArrayBuffer> {
  const fields = new Map<number, unknown>([
    [0, 2n],
    [1, shareInstance],
    [2, directoryId],
    [3, attemptId],
    [4, options.retryable ? 0x2007n : 0x2002n],
    [5, options.retryable],
    [6, options.retryable ? (options.retryAfterMs ?? 500n) : null],
  ])
  return Uint8Array.from(encode(fields, rfc8949EncodeOptions))
}

describe('catalog entry-lookup pure helpers', () => {
  it('binary-searches sorted pages and committed directories without linear scans', () => {
    const pages = Array.from({ length: 16 }, (_, pageIndex) =>
      syntheticPage(pageIndex, 16, [
        `file-${String(pageIndex * 2).padStart(2, '0')}.txt`,
        `file-${String(pageIndex * 2 + 1).padStart(2, '0')}.txt`,
      ]),
    )
    expect(findEntryInSortedPage(pages[0]!, 'file-00.txt')?.name).toBe('file-00.txt')
    expect(findEntryInSortedPage(pages[0]!, 'file-01.txt')?.name).toBe('file-01.txt')
    expect(findEntryInSortedPage(pages[0]!, 'file-00a.txt')).toBeUndefined()
    expect(pagePassedEntryName(pages[0]!, 'file-00a.txt')).toBe(true)
    expect(pagePassedEntryName(pages[0]!, 'file-01.txt')).toBe(false)
    expect(pagePassedEntryName(pages[0]!, 'file-02.txt')).toBe(false)

    const committed: CommittedDirectory = Object.freeze({
      directoryIdText: pages[0]!.directoryIdText,
      generationText: pages[0]!.generationText,
      directoryId: pages[0]!.directoryId,
      generation: pages[0]!.generation,
      pageCount: pages.length,
      entryCount: 32,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    const loadedIndices: number[] = []
    const hit = findCommittedEntry(committed, 'file-25.txt', (idx) => {
      loadedIndices.push(idx)
      return pages[idx]!
    })
    expect(hit?.entry.name).toBe('file-25.txt')
    expect(hit?.page.pageIndex).toBe(12)
    // Binary search over 16 pages visits at most 5 pages, never all 16.
    expect(loadedIndices.length).toBeLessThanOrEqual(5)

    expect(findCommittedEntry(committed, 'file-24a.txt', (idx) => pages[idx]!)).toBeUndefined()
    expect(findCommittedEntry(committed, 'aaa.txt', (idx) => pages[idx]!)).toBeUndefined()
    expect(findCommittedEntry(committed, 'zzz.txt', (idx) => pages[idx]!)).toBeUndefined()
  })

  it('classifies sparse cached pages into found, definite absent, and uncertain gaps', () => {
    const emptyRoot = syntheticPage(0, 1, [])
    expect(lookupCachedEntry([], 'a')).toEqual({ kind: 'uncertain' })
    expect(lookupCachedEntry([emptyRoot], 'a')).toEqual({ kind: 'absent' })

    const page0 = syntheticPage(0, 4, ['b', 'd'])
    const page1 = syntheticPage(1, 4, ['f', 'h'])
    const page3 = syntheticPage(3, 4, ['n', 'p'])

    // Definite hits & absences across contiguous prefix [0, 1].
    expect(lookupCachedEntry([page0, page1], 'a')).toEqual({ kind: 'absent' })
    expect(lookupCachedEntry([page0, page1], 'c')).toEqual({ kind: 'absent' })
    expect(lookupCachedEntry([page0, page1], 'e')).toEqual({ kind: 'absent' })
    expect(lookupCachedEntry([page0, page1], 'f')).toMatchObject({
      kind: 'found',
      match: { entry: { name: 'f' }, page: { pageIndex: 1 } },
    })
    expect(lookupCachedEntry([page0, page1], 'i')).toEqual({ kind: 'uncertain' })

    // Gap at page 2 between page1 and page3: names inside gap are uncertain, while page3 hits/straddles/past-terminal resolve in 0 RTT.
    expect(lookupCachedEntry([page0, page1, page3], 'k')).toEqual({ kind: 'uncertain' })
    expect(lookupCachedEntry([page0, page1, page3], 'o')).toEqual({ kind: 'absent' })
    expect(lookupCachedEntry([page0, page1, page3], 'p')).toMatchObject({
      kind: 'found',
      match: { entry: { name: 'p' }, page: { pageIndex: 3 } },
    })
    expect(lookupCachedEntry([page0, page1, page3], 'z')).toEqual({ kind: 'absent' })

    // Evicted page 0: names preceding first remaining cached page remain uncertain.
    expect(lookupCachedEntry([page3], 'a')).toEqual({ kind: 'uncertain' })
    expect(lookupCachedEntry([page3], 'n')).toMatchObject({
      kind: 'found',
      match: { entry: { name: 'n' }, page: { pageIndex: 3 } },
    })
  })
})

describe('CatalogClient.findEntry pipelined lookup and cache integration', () => {
  it('pipelines uncached lookups concurrently, stops early, avoids LRU pollution, and caches matched page + cursor for 0-RTT follow-up', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x31)
    const pages = await sealNumberedFilePages(fixture, dirId, signedCatalogIdentity(0x41), 8, 0x50)

    const fetched: number[] = []
    const aborted: number[] = []
    const gates = Array.from({ length: 8 }, () => deferred<void>())
    const started = Array.from({ length: 8 }, () => deferred<void>())
    let activeFetches = 0
    let maxConcurrentFetches = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request, signal) => {
          const idx = request.pageIndex
          fetched.push(idx)
          activeFetches += 1
          maxConcurrentFetches = Math.max(maxConcurrentFetches, activeFetches)
          started[idx]!.resolve()
          signal.addEventListener('abort', () => aborted.push(idx), { once: true })
          try {
            if (idx > 0) {
              await new Promise<void>((resolve, reject) => {
                if (signal.aborted) {
                  reject(signal.reason)
                  return
                }
                const onAbort = () => reject(signal.reason)
                signal.addEventListener('abort', onAbort, { once: true })
                void gates[idx]!.promise.then(() => {
                  signal.removeEventListener('abort', onAbort)
                  resolve()
                })
              })
            }
            signal.throwIfAborted()
            return pages[idx]!.object
          } finally {
            activeFetches -= 1
          }
        },
      },
    })

    try {
      const lookup = client.findEntry(dirId, 'item-04.bin')

      // After page 0 settles, pages 1, 2, 3 must all be dispatched concurrently (window = 3).
      await Promise.all([started[1]!.promise, started[2]!.promise, started[3]!.promise])
      expect(maxConcurrentFetches).toBe(3)
      expect(fetched).toEqual([0, 1, 2, 3])

      // Release pages 1..4 so page 4 matches while speculative pages 5..7 are in flight.
      gates[1]!.resolve()
      gates[2]!.resolve()
      gates[3]!.resolve()
      await started[4]!.promise
      gates[4]!.resolve()

      const match = await lookup
      expect(match?.entry.name).toBe('item-04.bin')
      expect(match?.page.pageIndex).toBe(4)

      // Matched page 4 and its immediate predecessor page 3 are retained in the browse LRU
      // (earlier pages 0..2 do not pollute cache).
      expect(cachedPageIndicesViaSession(client, dirId, 6)).toEqual([3, 4])
      // Speculative pages beyond page 4 that had started were aborted on match.
      expect(aborted.every((idx) => idx > 4)).toBe(true)

      // Immediate BrowseSession navigation to page 4 takes 0 RPCs and prefetches ONLY page 5 via
      // the parked cursor, while stepping back to page 3 also hits cache in 0 RPCs.
      const beforeNav = fetched.length
      const session = client.createBrowseSession()
      try {
        expect(session.peekCachedPage(dirId, 4)?.pageIndex).toBe(4)
        expect(session.peekCachedPage(dirId, 3)?.pageIndex).toBe(3)
        const navPage = await session.browsePage(dirId, 4)
        expect(navPage.pageIndex).toBe(4)
        await started[5]!.promise
        gates[5]!.resolve()
        expect(fetched.slice(beforeNav)).toEqual([5])

        const prevPage = await session.browsePage(dirId, 3)
        expect(prevPage.pageIndex).toBe(3)
        expect(fetched.slice(beforeNav)).toEqual([5])
      } finally {
        session.cancel()
      }
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('short-circuits on page 0 in 1 RTT for hits and alphabetically-passed misses without starting a pipeline', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x32)
    const pages = await sealPages(fixture, dirId, signedCatalogIdentity(0x42), [
      [{ kind: 'file', id: signedCatalogIdentity(0x60), name: 'delta.txt' }],
      [{ kind: 'file', id: signedCatalogIdentity(0x61), name: 'kappa.txt' }],
      [{ kind: 'file', id: signedCatalogIdentity(0x62), name: 'omega.txt' }],
    ])
    const fetched: number[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      // Missing name < 'delta.txt' stops on page 0 without writing page 0 into browseCache.
      await expect(client.findEntry(dirId, 'alpha.txt')).resolves.toBeUndefined()
      expect(fetched).toEqual([0])
      expect(cachedPageIndicesViaSession(client, dirId, 3)).toEqual([])

      // Hit on page 0 stops on page 0 and publishes page 0 into browseCache.
      const hit = await client.findEntry(dirId, 'delta.txt')
      expect(hit?.entry.name).toBe('delta.txt')
      expect(fetched).toEqual([0, 0])
      expect(cachedPageIndicesViaSession(client, dirId, 3)).toEqual([0])

      // Subsequent lookup on page 0 (hit or miss before 'delta.txt') resolves in 0 RTT.
      expect((await client.findEntry(dirId, 'delta.txt'))?.entry.name).toBe('delta.txt')
      expect(await client.findEntry(dirId, 'alpha.txt')).toBeUndefined()
      expect(fetched).toEqual([0, 0])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('resolves in 0 RTT from committed directories and sparse evicted browse cache pages', async () => {
    const fixture = createSignedCatalogFixture()
    const committedDir = signedCatalogIdentity(0x33)
    const sparseDir = signedCatalogIdentity(0x34)
    const committedPages = await sealNumberedFilePages(fixture, committedDir, signedCatalogIdentity(0x43), 6, 0x70)
    const sparsePages = await sealPages(fixture, sparseDir, signedCatalogIdentity(0x44), [
      [
        { kind: 'file', id: signedCatalogIdentity(0x80), name: 'a.txt' },
        { kind: 'file', id: signedCatalogIdentity(0x81), name: 'c.txt' },
      ],
      [
        { kind: 'file', id: signedCatalogIdentity(0x82), name: 'e.txt' },
        { kind: 'file', id: signedCatalogIdentity(0x83), name: 'g.txt' },
      ],
      [
        { kind: 'file', id: signedCatalogIdentity(0x84), name: 'i.txt' },
        { kind: 'file', id: signedCatalogIdentity(0x85), name: 'k.txt' },
      ],
    ])

    let fetches = 0
    // Tight browse cache holds ~1 page so browsing to page 2 evicts pages 0 and 1.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      browseCacheLimits: { maxBytes: 3_200 },
      operations: {
        fetchPage: async (request) => {
          fetches += 1
          if (request.directoryId[0] === committedDir[0]) {
            return committedPages[request.pageIndex]!.object
          }
          return sparsePages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await client.loadDirectory(committedDir)
      await session.browsePage(sparseDir, 2)
      expect(cachedPageIndicesViaSession(client, sparseDir, 3)).toEqual([2])

      fetches = 0
      expect((await client.findEntry(committedDir, 'item-04.bin'))?.page.pageIndex).toBe(4)
      expect(await client.findEntry(committedDir, 'item-99.bin')).toBeUndefined()
      expect((await client.findEntry(sparseDir, 'i.txt'))?.page.pageIndex).toBe(2)
      expect(await client.findEntry(sparseDir, 'j.txt')).toBeUndefined()
      expect(await client.findEntry(sparseDir, 'z.txt')).toBeUndefined()
      expect(fetches).toBe(0)
      // Under a 1-page browse cache, findEntry keeps matched page k fresher than k - 1 so k survives.
      const tightDir = signedCatalogIdentity(0x3b)
      const tightPages = await sealNumberedFilePages(fixture, tightDir, signedCatalogIdentity(0x4c), 3, 0xe8)
      const tightClient = new CatalogClient({
        descriptor: fixture.descriptor,
        browseCacheLimits: { maxBytes: 2_000 },
        operations: {
          fetchPage: async (request) => tightPages[request.pageIndex]!.object,
        },
      })
      try {
        const hit = await tightClient.findEntry(tightDir, 'item-02.bin')
        expect(hit?.page.pageIndex).toBe(2)
        expect(cachedPageIndicesViaSession(tightClient, tightDir, 3)).toEqual([2])
      } finally {
        tightClient.close()
      }
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('deduplicates against in-flight BrowseSession prefetch, retries retryable DirectoryFailure when explicitRetry is set, and rejects generation switches', async () => {
    const fixture = createSignedCatalogFixture()
    const dedupDir = signedCatalogIdentity(0x35)
    const retryDir = signedCatalogIdentity(0x36)
    const driftDir = signedCatalogIdentity(0x37)
    const dedupPages = await sealNumberedFilePages(fixture, dedupDir, signedCatalogIdentity(0x45), 3, 0x90)
    const retryPages = await sealNumberedFilePages(fixture, retryDir, signedCatalogIdentity(0x46), 2, 0xa0)
    const driftGen1 = await sealNumberedFilePages(fixture, driftDir, signedCatalogIdentity(0x47), 2, 0xb0)
    const driftGen2 = await sealNumberedFilePages(fixture, driftDir, signedCatalogIdentity(0x48), 2, 0xc0)
    const retryableFail = encodeDirectoryFailure(
      fixture.descriptor.shareInstance,
      retryDir,
      signedCatalogIdentity(0xd1),
      { retryable: true, retryAfterMs: 500n },
    )

    const prefetchStarted = deferred<void>()
    const releasePrefetch = deferred<void>()
    const dedupPage2Started = deferred<void>()
    const fetchedDedup: number[] = []
    let nowMs = 1_000
    let retryAttempts = 0
    let driftAttempts = 0
    const failProtocol = vi.fn(async () => undefined)

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      now: () => nowMs,
      operations: {
        failProtocol,
        fetchPage: async (request) => {
          if (request.directoryId[0] === dedupDir[0]) {
            fetchedDedup.push(request.pageIndex)
            if (request.pageIndex === 1) {
              prefetchStarted.resolve()
              await releasePrefetch.promise
            } else if (request.pageIndex === 2) {
              dedupPage2Started.resolve()
            }
            return dedupPages[request.pageIndex]!.object
          }
          if (request.directoryId[0] === retryDir[0]) {
            retryAttempts += 1
            if (retryAttempts === 1) return retryableFail
            return retryPages[request.pageIndex]!.object
          }
          driftAttempts += 1
          return driftAttempts === 1 ? driftGen1[0]!.object : driftGen2[request.pageIndex]!.object
        },
      },
    })

    try {
      // 1. Deduplicate with active BrowseSession page-1 prefetch and survive session cancellation.
      const session = client.createBrowseSession()
      try {
        await session.browsePage(dedupDir, 0)
        await prefetchStarted.promise
        const lookup = client.findEntry(dedupDir, 'item-01.bin')
        // Once the pipeline dispatches page 2, it has already joined the in-flight page-1 flight.
        await dedupPage2Started.promise
        session.cancel()
        releasePrefetch.resolve()
        const match = await lookup
        expect(match?.entry.name).toBe('item-01.bin')
        // Strictly one wire fetch for page 0 (cached) and page 1 (shared across prefetch + findEntry).
        expect(fetchedDedup.filter((idx) => idx === 0)).toEqual([0])
        expect(fetchedDedup.filter((idx) => idx === 1)).toEqual([1])
      } finally {
        session.cancel()
      }

      // 2. Respect retry backoff and succeed after cooldown with explicitRetry: true.
      await expect(client.findEntry(retryDir, 'item-01.bin', { explicitRetry: true }))
        .rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(client.findEntry(retryDir, 'item-01.bin', { explicitRetry: true }))
        .rejects.toBeInstanceOf(DirectoryFailureError)
      expect(retryAttempts).toBe(1)

      nowMs = 2_000
      const retried = await client.findEntry(retryDir, 'item-01.bin', { explicitRetry: true })
      expect(retried?.entry.name).toBe('item-01.bin')
      expect(retried?.page.pageIndex).toBe(1)
      expect(peekCachedPageViaSession(client, retryDir, 1)?.pageIndex).toBe(1)

      // 2b. Non-retryable DirectoryFailure rejects without retrying even when explicitRetry is true.
      const permanentDir = signedCatalogIdentity(0x3a)
      const permanentFail = encodeDirectoryFailure(
        fixture.descriptor.shareInstance,
        permanentDir,
        signedCatalogIdentity(0xd9),
        { retryable: false },
      )
      let permanentAttempts = 0
      const permanentClient = new CatalogClient({
        descriptor: fixture.descriptor,
        operations: {
          fetchPage: async () => {
            permanentAttempts += 1
            return permanentFail
          },
        },
      })
      try {
        await expect(permanentClient.findEntry(permanentDir, 'item-00.bin', { explicitRetry: true }))
          .rejects.toBeInstanceOf(DirectoryFailureError)
        await expect(permanentClient.findEntry(permanentDir, 'item-00.bin', { explicitRetry: true }))
          .rejects.toBeInstanceOf(DirectoryFailureError)
        expect(permanentAttempts).toBe(1)
      } finally {
        permanentClient.close()
      }

      // 3. Enforce single-generation invariant across cached observation and subsequent findEntry.
      await expect(client.findEntry(driftDir, 'aaa-before.bin')).resolves.toBeUndefined()
      await expect(client.findEntry(driftDir, 'item-01.bin')).rejects.toBeInstanceOf(CatalogClientError)
      expect(failProtocol).toHaveBeenCalledTimes(1)
    } finally {
      client.close()
      fixture.close()
    }
  })
})

describe('JoinedBrowserShare.findEntry and findReplacementFile integration', () => {
  it('resolves multi-level findReplacementFile through JoinedBrowserShare with 0-RTT navigation and selection projection afterwards', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const docsId = signedCatalogIdentity(0x38)
    const rootPages = await sealPages(fixture, rootId, signedCatalogIdentity(0x49), [
      [{ kind: 'file', id: signedCatalogIdentity(0xd2), name: 'a-first.txt' }],
      [{ kind: 'file', id: signedCatalogIdentity(0xd3), name: 'b-second.txt' }],
      [{ kind: 'directory', id: docsId, name: 'docs' }],
      [{ kind: 'file', id: signedCatalogIdentity(0xd4), name: 'z-last.txt' }],
    ])
    const docsPages = await sealPages(fixture, docsId, signedCatalogIdentity(0x4a), [
      [{ kind: 'file', id: signedCatalogIdentity(0xd5), name: 'a-note.txt' }],
      [{ kind: 'file', id: signedCatalogIdentity(0xd6), name: 'm-note.txt' }],
      [{ kind: 'file', id: signedCatalogIdentity(0xd7), name: 'stale.txt', expectedSize: 256n }],
      [{ kind: 'file', id: signedCatalogIdentity(0xd8), name: 'z-note.txt' }],
    ])

    let wireFetches = 0
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request) => {
          wireFetches += 1
          if (request.directoryId[0] === rootId[0]) {
            return rootPages[request.pageIndex]!.object
          }
          return docsPages[request.pageIndex]!.object
        },
      },
    })
    const joined = new JoinedBrowserShare({
      descriptor: fixture.descriptor,
      supervisor: { close: async () => undefined } as never,
      catalog: client,
      publicShareId: 'replacement-e2e',
      senderKeyHash: new Uint8Array(32),
    })
    const failure: SourceRevisionFailure = Object.freeze({
      entryId: 'entry-stale',
      path: Object.freeze(['docs', 'stale.txt']),
      sourcePath: Object.freeze(['docs', 'stale.txt']),
      reason: 'source-changed',
    })
    const task: RetainedTaskSnapshot = Object.freeze({
      taskId: 'task-1',
      shareInstance: fixture.descriptor.shareInstanceId,
      selectionKey: 'sel-1',
      backend: 'opfs',
      lifecycle: transitionReceiveState(initialReceiveState('task-1'), {
        kind: 'partial',
        reason: 'failures',
        savedFiles: 1n,
        failedFiles: 1n,
      }),
      actions: Object.freeze(['save-partial' as const, 'discard' as const]),
      activeElsewhere: false,
      canSavePartial: true,
      sourceRevisionFailures: Object.freeze({
        shareInstance: fixture.descriptor.shareInstanceId,
        count: 1n,
        files: Object.freeze([failure]),
      }),
    })

    try {
      const found = await findReplacementFile(joined, task, failure, new AbortController().signal)
      expect(found.entry.name).toBe('stale.txt')
      expect(found.page.pageIndex).toBe(2)
      expect(found.directories.map((dir) => dir.path)).toEqual([[], ['docs']])

      // Both immediate navigation to found.page AND selection shape projection hit cached matched pages in 0 RTT.
      const fetchesAfterLookup = wireFetches
      joined.selectOnlyFile(found.entry, found.page.directory.ancestry)
      const session = joined.createBrowseSession()
      try {
        expect(session.peekCachedPage(found.page.directory, found.page.pageIndex)?.pageIndex).toBe(2)
        expect(session.peekCachedPage(found.page.directory, found.page.pageIndex - 1)?.pageIndex).toBe(1)
        const navPage = await session.page(found.page.directory, found.page.pageIndex)
        expect(navPage.pageIndex).toBe(2)
        // Clicking Previous immediately after source replacement hits retained page k - 1 in 0 RTT.
        const prevPage = await session.page(found.page.directory, found.page.pageIndex - 1)
        expect(prevPage.pageIndex).toBe(1)
        // Cancel session before inspecting selection so page-3 prefetch does not race our 0-RTT assertion.
        session.cancel()
      } finally {
        session.cancel()
      }
      const shape = await joined.inspectSelection(joined.selection.snapshot(), new AbortController().signal)
      expect(shape).toEqual({
        kind: 'single-file',
        file: found.entry,
        sourcePath: ['docs', 'stale.txt'],
        exactBytes: 256n,
      })
      // Allow at most 1 speculative prefetch (docs#3) from session.page; zero re-fetches of root or docs#0..2.
      expect(wireFetches - fetchesAfterLookup).toBeLessThanOrEqual(1)

      // Missing leaf rejects with ReplacementFileNotFoundError.
      const missingFailure: SourceRevisionFailure = Object.freeze({
        entryId: 'entry-missing',
        path: Object.freeze(['docs', 'missing.txt']),
        sourcePath: Object.freeze(['docs', 'missing.txt']),
        reason: 'source-changed',
      })
      const missingTask: RetainedTaskSnapshot = Object.freeze({
        ...task,
        sourceRevisionFailures: Object.freeze({
          shareInstance: fixture.descriptor.shareInstanceId,
          count: 1n,
          files: Object.freeze([missingFailure]),
        }),
      })
      await expect(
        findReplacementFile(joined, missingTask, missingFailure, new AbortController().signal),
      ).rejects.toBeInstanceOf(ReplacementFileNotFoundError)
    } finally {
      await joined.close()
      fixture.close()
    }
  })

  it('aborts in-flight pipelined findEntry immediately on AbortSignal without polluting cache', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x39)
    const pages = await sealNumberedFilePages(fixture, dirId, signedCatalogIdentity(0x4b), 5, 0xe0)
    const page1Started = deferred<void>()
    const abortedPages: number[] = []
    const controller = new AbortController()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          if (request.pageIndex === 0) return pages[0]!.object
          if (request.pageIndex === 1) page1Started.resolve()
          return new Promise<Uint8Array<ArrayBuffer>>((_resolve, reject) => {
            signal.addEventListener('abort', () => {
              abortedPages.push(request.pageIndex)
              reject(signal.reason)
            }, { once: true })
          })
        },
      },
    })

    try {
      const lookup = client.findEntry(dirId, 'item-04.bin', { signal: controller.signal })
      await page1Started.promise
      controller.abort(new DOMException('Cancelled lookup', 'AbortError'))
      await expect(lookup).rejects.toMatchObject({ name: 'AbortError' })
      expect(abortedPages).toContain(1)
      expect(cachedPageIndicesViaSession(client, dirId, 6)).toEqual([])
    } finally {
      client.close()
      fixture.close()
    }
  })
})
