import { describe, expect, it } from 'vitest'

import { CatalogClient } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import type { CatalogEntry } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from './signed-catalog-fixture'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((ok, fail) => {
    resolve = ok
    reject = fail
  })
  return { promise, resolve, reject }
}

function makeFileId(seed: number, dirByte: number, pageIndex: number): Uint8Array<ArrayBuffer> {
  const entryId = new Uint8Array(16)
  entryId[0] = seed & 0xff
  entryId[1] = dirByte & 0xff
  entryId[15] = pageIndex + 1
  return entryId
}

async function buildGenerationPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  options: { readonly entrySeedBase?: number; readonly sizeMultiplier?: bigint } = {},
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const seedBase = options.entrySeedBase ?? 0x80
  const sizeMultiplier = options.sizeMultiplier ?? 100n
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const entryId = makeFileId(seedBase + pageIndex, directoryId[0] ?? 1, pageIndex)
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount: 0n,
      entries: [{
        kind: 'file',
        id: entryId,
        name: `file-${String(pageIndex).padStart(4, '0')}.bin`,
        expectedSize: BigInt(pageIndex + 1) * sizeMultiplier,
      }],
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

function makeFileSelectionEntry(
  seed: number,
  dirByte: number,
  pageIndex: number,
  expectedSize: bigint,
): Extract<CatalogEntry, { kind: 'file' }> {
  const id = makeFileId(seed, dirByte, pageIndex)
  return Object.freeze({
    kind: 'file',
    id,
    idText: encodeBase64Url(id),
    name: `file-${String(pageIndex).padStart(4, '0')}.bin`,
    expectedSize,
  })
}

describe('browse cache monotonic generation guard', () => {
  it('prevents a late in-flight older-generation page from wiping a fresher generation cache or cursor', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x71)
    const gen1 = signedCatalogIdentity(0x81)
    const gen2 = signedCatalogIdentity(0x82)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })

    let activePages = gen1Pages
    const gen1Page2Started = deferred<void>()
    const releaseGen1Page2 = deferred<void>()
    const fetched: string[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Retain at most 1 single-entry page (~1.7 KiB) so scrolling to page 1 evicts page 0.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          fetched.push(`${reqGen}#${request.pageIndex}`)
          if (request.pageIndex === 2 && reqGen === gen1Text) {
            gen1Page2Started.resolve()
            await releaseGen1Page2.promise
            return gen1Pages[2]!.object
          }
          if (reqGen === gen1Text) return gen1Pages[request.pageIndex]!.object
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      await client.browsePage(dirId, 1)

      // Start an in-flight G1 prefetch for page 2, then switch remote to G2 and rewind page 0.
      const stalePrefetch = client.prefetchPage(dirId, 2)
      await gen1Page2Started.promise

      activePages = gen2Pages
      const freshPage0 = await client.browsePage(dirId, 0)
      expect(freshPage0.generationText).toBe(gen2Text)

      // Release late G1#2: it must not clear or overwrite G2#0 or G2's parked cursor.
      releaseGen1Page2.resolve()
      await stalePrefetch

      expect(client.peekCachedPages(dirId).map(page => `${page.generationText}#${page.pageIndex}`))
        .toEqual([`${gen2Text}#0`])

      // Advancing to page 1 reuses G2's parked cursor in 1 RTT without rewinding to page 0.
      const fetchedBeforePage1 = fetched.length
      const freshPage1 = await client.browsePage(dirId, 1)
      expect(freshPage1.generationText).toBe(gen2Text)
      expect(fetched.slice(fetchedBeforePage1)).toEqual([`${gen2Text}#1`])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('inherits cached-prefix originSeq after cursor eviction so replayed G1 cannot outrank concurrent G2', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x72)
    const dirB = signedCatalogIdentity(0x73)
    const dirC = signedCatalogIdentity(0x74)
    const gen1 = signedCatalogIdentity(0x83)
    const gen2 = signedCatalogIdentity(0x84)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirA, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirA, gen2, 3, { entrySeedBase: 0x30 })
    const dirBPages = await buildGenerationPages(fixture, dirB, signedCatalogIdentity(0x85), 2, { entrySeedBase: 0x50 })
    const dirCPages = await buildGenerationPages(fixture, dirC, signedCatalogIdentity(0x86), 2, { entrySeedBase: 0x70 })

    const gen1Page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()
    let activePagesA = gen1Pages
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Holds 2 single-entry pages (~1.7 KiB each) and 1 cursor: dirB#0 evicts dirA cursor while keeping dirA#0.
      browseCacheLimits: { maxBytes: 3_800, maxCursors: 1 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) return dirBPages[request.pageIndex]!.object
          if (request.directoryId[0] === dirC[0]) return dirCPages[request.pageIndex]!.object
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (request.pageIndex === 1 && reqGen === gen1Text) {
            gen1Page1Started.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePagesA[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirA, 0)
      await client.browsePage(dirB, 0) // Evicts dirA's parked cursor while keeping dirA#0 in LRU.

      // dirA#1 replays cached G1#0 (inheriting G1's originSeq) and suspends on G1#1.
      const replayedG1 = client.browsePage(dirA, 1)
      await gen1Page1Started.promise

      // Touch dirB#0 and load dirC#0 to evict dirA#0 so dirA#0 fetches fresh G2#0.
      await client.browsePage(dirB, 0)
      await client.browsePage(dirC, 0)
      expect(client.peekCachedPage(dirA, 0)).toBeUndefined()

      activePagesA = gen2Pages
      const freshG2 = await client.browsePage(dirA, 0)
      expect(freshG2.generationText).toBe(gen2Text)

      releaseGen1Page1.resolve()
      await replayedG1

      expect(client.peekCachedPages(dirA).map(page => `${page.generationText}#${page.pageIndex}`))
        .toEqual([`${gen2Text}#0`])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('keeps same-generation flight deduplication and parked cursor intact after a page-0 rewind', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x7c)
    const siblingId = signedCatalogIdentity(0x7d)
    const gen1 = signedCatalogIdentity(0x93)
    const pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const siblingPages = await buildGenerationPages(fixture, siblingId, signedCatalogIdentity(0x94), 1)

    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    let page1Fetches = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === siblingId[0]) return siblingPages[0]!.object
          if (request.pageIndex === 1) {
            page1Fetches += 1
            page1Started.resolve()
            await releasePage1.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const prefetch1 = client.prefetchPage(dirId, 1)
      await page1Started.promise

      // Evict dirId#0 and re-fetch same-generation page 0 (bumps originSeq without changing generation).
      await client.browsePage(siblingId, 0)
      const rewound0 = await client.browsePage(dirId, 0)
      expect(rewound0.generationText).toBe(encodeBase64Url(gen1))

      // Primary browse for page 1 must STILL join the in-flight same-generation prefetch.
      const primary1 = client.browsePage(dirId, 1)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      releasePage1.resolve()
      const [page1] = await Promise.all([primary1, prefetch1])
      expect(page1.pageIndex).toBe(1)
      expect(page1Fetches).toBe(1)
    } finally {
      client.close()
      fixture.close()
    }
  })
})

describe('browse generation coordination across flights, scanner retention, eviction, and shape probing', () => {
  it('does not deduplicate a fresh generation browse onto a stale in-flight older-generation flight', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x75)
    const siblingId = signedCatalogIdentity(0x76)
    const gen1 = signedCatalogIdentity(0x87)
    const gen2 = signedCatalogIdentity(0x88)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const siblingPages = await buildGenerationPages(fixture, siblingId, signedCatalogIdentity(0x89), 1)

    let activePages = gen1Pages
    const gen1Page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === siblingId[0]) return siblingPages[0]!.object
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (request.pageIndex === 1 && reqGen === gen1Text) {
            gen1Page1Started.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const stalePrefetch = client.prefetchPage(dirId, 1)
      await gen1Page1Started.promise

      // Evict dirId#0 and fetch fresh G2#0 while G1#1 is still stalled in flight.
      await client.browsePage(siblingId, 0)
      activePages = gen2Pages
      const g2Page0 = await client.browsePage(dirId, 0)
      expect(g2Page0.generationText).toBe(gen2Text)

      // Asking for page 1 now must NOT join stalled G1#1; it must fetch G2#1 immediately.
      const g2Page1 = await client.browsePage(dirId, 1)
      expect(g2Page1.generationText).toBe(gen2Text)

      releaseGen1Page1.resolve()
      await stalePrefetch
      expect(client.peekCachedPage(dirId, 1)?.generationText).toBe(gen2Text)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('switches a multi-step browse cleanly to G2 when G2 supersedes G1 mid-advance', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x77)
    const siblingId = signedCatalogIdentity(0x78)
    const gen1 = signedCatalogIdentity(0x8a)
    const gen2 = signedCatalogIdentity(0x8b)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 4, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 4, { entrySeedBase: 0x40 })
    const siblingPages = await buildGenerationPages(fixture, siblingId, signedCatalogIdentity(0x8c), 1)

    let activePages = gen1Pages
    const gen1Page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()
    const fetchedG1Pages: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === siblingId[0]) return siblingPages[0]!.object
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (reqGen === gen1Text) {
            fetchedG1Pages.push(request.pageIndex)
            if (request.pageIndex === 1) {
              gen1Page1Started.resolve()
              await releaseGen1Page1.promise
            }
            return gen1Pages[request.pageIndex]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const multiStep = client.browsePage(dirId, 3)
      await gen1Page1Started.promise

      await client.browsePage(siblingId, 0)
      activePages = gen2Pages
      const g2Page0 = await client.browsePage(dirId, 0)
      expect(g2Page0.generationText).toBe(gen2Text)

      releaseGen1Page1.resolve()
      const page3 = await multiStep
      expect(page3.generationText).toBe(gen2Text)
      expect(page3.pageIndex).toBe(3)
      // Never issued doomed G1#2 or G1#3 after G2 superseded G1.
      expect(fetchedG1Pages).toEqual([1])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('prevents a stale scanDirectory retain action from clobbering a fresher generation cache', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x7e)
    const siblingId = signedCatalogIdentity(0x7f)
    const gen1 = signedCatalogIdentity(0x95)
    const gen2 = signedCatalogIdentity(0x96)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const siblingPages = await buildGenerationPages(fixture, siblingId, signedCatalogIdentity(0x97), 1)

    let activePages = gen1Pages
    const scanPage1Started = deferred<void>()
    const releaseScanPage1 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === siblingId[0]) return siblingPages[0]!.object
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (request.pageIndex === 1 && reqGen === gen1Text) {
            scanPage1Started.resolve()
            await releaseScanPage1.promise
            return gen1Pages[1]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const scanTask = client.scanDirectory(dirId, (page) => (
        page.pageIndex === 1 ? 'retain-and-stop' : 'continue'
      ))
      await scanPage1Started.promise

      // Evict G1#0 and switch browseCache to G2#0 while G1 scan is suspended on G1#1.
      await client.browsePage(siblingId, 0)
      activePages = gen2Pages
      const g2Page0 = await client.browsePage(dirId, 0)
      expect(g2Page0.generationText).toBe(gen2Text)

      releaseScanPage1.resolve()
      await scanTask

      expect(client.peekCachedPages(dirId).map(page => `${page.generationText}#${page.pageIndex}`))
        .toEqual([`${gen2Text}#0`])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('keeps the generation guard active across full LRU eviction during an in-flight older-generation fetch', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x79)
    const siblingA = signedCatalogIdentity(0x7a)
    const siblingB = signedCatalogIdentity(0x7b)
    const gen1 = signedCatalogIdentity(0x8d)
    const gen2 = signedCatalogIdentity(0x8e)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const siblingAPages = await buildGenerationPages(fixture, siblingA, signedCatalogIdentity(0x8f), 2)
    const siblingBPages = await buildGenerationPages(fixture, siblingB, signedCatalogIdentity(0x90), 2)

    let activePages = gen1Pages
    const gen1Page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Single page (~1.7 KiB) and single cursor slot so browsing siblingB evicts all G2 state of dirId.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 1 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === siblingA[0]) return siblingAPages[request.pageIndex]!.object
          if (request.directoryId[0] === siblingB[0]) return siblingBPages[request.pageIndex]!.object
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (request.pageIndex === 1 && reqGen === gen1Text) {
            gen1Page1Started.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const stalePrefetch = client.prefetchPage(dirId, 1)
      await gen1Page1Started.promise

      await client.browsePage(siblingA, 0)
      activePages = gen2Pages
      const g2Page0 = await client.browsePage(dirId, 0)
      expect(g2Page0.generationText).toBe(gen2Text)

      await client.browsePage(siblingB, 0)
      expect(client.peekCachedPage(dirId, 0)).toBeUndefined()

      // Even though G2 was evicted, the pinned originSeq barrier blocks late G1#1 resurrection.
      releaseGen1Page1.resolve()
      await stalePrefetch
      expect(client.peekCachedPage(dirId, 1)).toBeUndefined()
      expect(client.peekCachedPage(siblingB, 0)?.directoryIdText).toBe(encodeBase64Url(siblingB))
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('lets inspectSelectionShape converge on G2 cleanly even while a stale G1 prefetch is still in flight', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const gen1 = signedCatalogIdentity(0x91)
    const gen2 = signedCatalogIdentity(0x92)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)

    const gen1Pages = await buildGenerationPages(fixture, rootId, gen1, 3, {
      entrySeedBase: 0x20,
      sizeMultiplier: 100n,
    })
    const gen2Pages = await buildGenerationPages(fixture, rootId, gen2, 3, {
      entrySeedBase: 0x20,
      sizeMultiplier: 300n,
    })

    let activePages = gen1Pages
    const gen1Page2Started = deferred<void>()
    const releaseGen1Page2 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          const reqGen = request.generation === undefined ? 'unpinned' : encodeBase64Url(request.generation)
          if (request.pageIndex === 2 && reqGen === gen1Text) {
            gen1Page2Started.resolve()
            await releaseGen1Page2.promise
            return gen1Pages[2]!.object
          }
          if (reqGen === gen2Text) return gen2Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(rootId, 0)
      await client.browsePage(rootId, 1)
      const stalePrefetch = client.prefetchPage(rootId, 2)
      await gen1Page2Started.promise

      activePages = gen2Pages

      const policy = new SelectionPolicy(false)
      policy.set(makeFileSelectionEntry(0x20, rootId[0] ?? 1, 0, 100n), [rootIdText], true)
      policy.set(makeFileSelectionEntry(0x22, rootId[0] ?? 1, 2, 300n), [rootIdText], true)

      const shape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(shape).toEqual({
        kind: 'tree',
        suggestedName: 'windshare-download',
        rootPath: [],
        knownFileCount: 2,
        // G2 sizes: page 0 (300n) + page 2 (900n) = 1200n.
        knownBytes: 1_200n,
        complete: true,
      })

      releaseGen1Page2.resolve()
      await stalePrefetch
      expect(client.peekCachedPages(rootId).every(page => page.generationText === gen2Text)).toBe(true)
    } finally {
      client.close()
      fixture.close()
    }
  })
})
