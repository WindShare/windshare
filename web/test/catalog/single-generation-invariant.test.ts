import { describe, expect, it } from 'vitest'

import { CatalogBrowseCoordinator } from '../../src/catalog/browse-session'
import { CatalogClient, CatalogClientError, CatalogProtocolError } from '../../src/catalog/client'
import { streamDirectoryPagesUnordered } from '../../src/catalog/directory-scan'
import { CatalogPageFetcher, identityText } from '../../src/catalog/page-fetcher'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
  type CatalogDirectoryStaging,
  type CatalogPageStore,
} from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { CborError } from '../../src/protocol/cbor'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import {
  cachedPageIndicesViaSession,
  createBrowseCoordinatorHarness,
  createSignedCatalogFixture,
  peekCachedPageViaSession,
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
  options: {
    readonly entrySeedBase?: number
    readonly sizeMultiplier?: bigint
    readonly omittedCount?: bigint
  } = {},
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const seedBase = options.entrySeedBase ?? 0x80
  const sizeMultiplier = options.sizeMultiplier ?? 100n
  const omittedCount = options.omittedCount ?? 0n
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const entryId = makeFileId(seedBase + pageIndex, directoryId[0] ?? 1, pageIndex)
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount,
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

describe('catalog single-generation invariant', () => {
  it('invokes failProtocol when a directory switches generation after browse LRU eviction', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x71)
    const otherDirId = signedCatalogIdentity(0x72)
    const gen1Pages = await buildGenerationPages(fixture, dirId, signedCatalogIdentity(0x81), 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, signedCatalogIdentity(0x82), 3, { entrySeedBase: 0x40 })
    const otherPages = await buildGenerationPages(fixture, otherDirId, signedCatalogIdentity(0x83), 2, { entrySeedBase: 0x70 })
    const protocolFailures: unknown[] = []
    let serveGen2 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Retain at most one single-entry page and one cursor so browsing otherDirId evicts dirId completely.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 1 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === otherDirId[0]) return otherPages[request.pageIndex]!.object
          return (serveGen2 ? gen2Pages : gen1Pages)[request.pageIndex]!.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await session.browsePage(otherDirId, 0)
      expect(cachedPageIndicesViaSession(client, dirId, 2)).toEqual([])

      serveGen2 = true
      await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(cachedPageIndicesViaSession(client, dirId, 2)).toEqual([])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('invokes failProtocol when concurrent browse flights observe conflicting generations', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x73)
    const gen1 = signedCatalogIdentity(0x84)
    const gen2 = signedCatalogIdentity(0x85)
    const gen1Text = encodeBase64Url(gen1)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildGenerationPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const gen1Page2Started = deferred<void>()
    const releaseGen1Page2 = deferred<void>()
    const protocolFailures: unknown[] = []
    let activePages = gen1Pages

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          const reqGen = request.generation === undefined ? undefined : encodeBase64Url(request.generation)
          if (request.pageIndex === 2 && reqGen === gen1Text) {
            gen1Page2Started.resolve()
            await releaseGen1Page2.promise
            return gen1Pages[2]!.object
          }
          if (reqGen === gen1Text) return gen1Pages[request.pageIndex]!.object
          return activePages[request.pageIndex]!.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      await sessionA.browsePage(dirId, 0)
      await sessionA.browsePage(dirId, 1)
      // Evicted page 0; start G1 page 2 in flight while switching remote page 0 to G2.
      const inFlightPage2 = sessionA.browsePage(dirId, 2)
      await gen1Page2Started.promise

      activePages = gen2Pages
      await expect(sessionB.browsePage(dirId, 0)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)

      // The invalidated in-flight page-2 flight resolves cleanly without reviving a conflicting generation.
      releaseGen1Page2.resolve()
      await expect(inFlightPage2).rejects.toBeInstanceOf(CatalogClientError)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('invokes failProtocol when scanDirectoryUnordered or inspectSelectionShape observes a conflicting generation', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const gen1Pages = await buildGenerationPages(fixture, rootId, signedCatalogIdentity(0x86), 3, { entrySeedBase: 0x20 })
    const gen2Pages = await buildGenerationPages(fixture, rootId, signedCatalogIdentity(0x87), 3, { entrySeedBase: 0x50 })
    const protocolFailures: unknown[] = []
    let serveGen2 = false
    let page0Fetches = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Retain only 1 page so scrolling to page 2 evicts page 0.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) page0Fetches += 1
          return (serveGen2 ? gen2Pages : gen1Pages)[request.pageIndex]!.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(rootId, 0)
      await session.browsePage(rootId, 1)
      await session.browsePage(rootId, 2)
      expect(peekCachedPageViaSession(client, rootId, 0)).toBeUndefined()
      expect(peekCachedPageViaSession(client, rootId, 2)?.pageIndex).toBe(2)

      // Target on page 0 forces inspectSelectionShape to scan uncached page 0.
      const policy = new SelectionPolicy(false)
      policy.set(makeFileSelectionEntry(0x20, rootId[0]!, 0, 100n), [rootIdText], true)
      serveGen2 = true

      await expect(
        inspectSelectionShape(fixture.descriptor, client, policy.snapshot(), new AbortController().signal),
      ).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      // Fails fast on the conflicting page 0 with no generation-change retry.
      expect(page0Fetches).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('preserves same-generation flight deduplication and parked cursor across a page-0 rewind', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x74)
    const gen1 = signedCatalogIdentity(0x88)
    const gen1Text = encodeBase64Url(gen1)
    const gen1Pages = await buildGenerationPages(fixture, dirId, gen1, 4, { entrySeedBase: 0x30 })
    const page2Started = deferred<void>()
    const releasePage2 = deferred<void>()
    const fetched: number[] = []

    const coordinator = createBrowseCoordinatorHarness({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Fits 2 single-entry pages (~3.4 KiB) so advancing to page 2 evicts page 0.
      browseCacheLimits: { maxBytes: 4 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          if (request.pageIndex === 2) {
            page2Started.resolve()
            await releasePage2.promise
          }
          return gen1Pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await coordinator.browsePage(dirId, 0)
      await coordinator.browsePage(dirId, 1)

      // Start page 2 (evicting page 0 on commit) and verify concurrent waiters deduplicate.
      const firstPage2 = coordinator.browsePage(dirId, 2)
      await page2Started.promise
      const joinedPage2 = coordinator.browsePage(dirId, 2)
      releasePage2.resolve()

      const [page2A, page2B] = await Promise.all([firstPage2, joinedPage2])
      expect(page2A.generationText).toBe(gen1Text)
      expect(page2B.generationText).toBe(gen1Text)
      expect(coordinator.peekCachedPage(dirId, 0)).toBeUndefined()

      // Rewinding to evicted page 0 on the same generation preserves page 2 and parked cursor@3
      // so advancing directly to page 3 needs only 1 RPC (page 3, no re-fetch of pages 1 or 2).
      const rewound0 = await coordinator.browsePage(dirId, 0)
      expect(rewound0.generationText).toBe(gen1Text)
      const page3 = await coordinator.browsePage(dirId, 3)
      expect(page3.generationText).toBe(gen1Text)
      expect(page3.pageIndex).toBe(3)
      expect(fetched).toEqual([0, 1, 2, 0, 3])
    } finally {
      coordinator.close()
      fixture.close()
    }
  })

  it('invokes failProtocol on same-generation fork splicing and metadata mutations across LRU eviction', async () => {
    const fixture = createSignedCatalogFixture()
    const caseSeeds = {
      'fork-splice': 0xb1,
      'page-count-mutation': 0xb2,
      'omitted-count-mutation': 0xb3,
      'post-full-eviction-page0': 0xb4,
    } as const
    const runEquivocationCase = async (
      mode: keyof typeof caseSeeds,
    ) => {
      const seed = caseSeeds[mode]
      const dirId = signedCatalogIdentity(seed)
      const otherDirId = signedCatalogIdentity(seed + 0x10)
      const generation = signedCatalogIdentity(seed + 0x20)
      const forkA = await buildGenerationPages(fixture, dirId, generation, 3, {
        entrySeedBase: 0x10,
        sizeMultiplier: 100n,
        omittedCount: 0n,
      })
      let equivocated: readonly SealedCatalogPage[]
      if (mode === 'page-count-mutation') {
        equivocated = await buildGenerationPages(fixture, dirId, generation, 1, { entrySeedBase: 0x50 })
      } else if (mode === 'omitted-count-mutation') {
        equivocated = await buildGenerationPages(fixture, dirId, generation, 3, { entrySeedBase: 0x50, omittedCount: 2n })
      } else {
        equivocated = await buildGenerationPages(fixture, dirId, generation, 3, { entrySeedBase: 0x50, sizeMultiplier: 200n })
      }
      const otherPages = await buildGenerationPages(fixture, otherDirId, signedCatalogIdentity(seed + 0x30), 1, {
        entrySeedBase: 0x70,
      })
      const protocolFailures: unknown[] = []
      let serveEquivocated = false

      const client = new CatalogClient({
        descriptor: fixture.descriptor,
        store: new MemoryCatalogPageStore(),
        // Retain at most 1 single-entry page so page 1 evicts page 0 while keeping page 1 + cursor@2.
        browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 1 },
        operations: {
          fetchPage: async (request) => {
            if (request.directoryId[0] === otherDirId[0]) return otherPages[request.pageIndex]!.object
            return (serveEquivocated ? equivocated : forkA)[request.pageIndex]!.object
          },
          failProtocol: async (reason) => {
            protocolFailures.push(reason)
          },
        },
      })

      const session = client.createBrowseSession()
      try {
        await session.browsePage(dirId, 0)
        if (mode === 'post-full-eviction-page0') {
          await session.browsePage(otherDirId, 0)
          expect(cachedPageIndicesViaSession(client, dirId, 2)).toEqual([])
        } else {
          await session.browsePage(dirId, 1)
          expect(peekCachedPageViaSession(client, dirId, 0)).toBeUndefined()
          expect(peekCachedPageViaSession(client, dirId, 1)?.pageIndex).toBe(1)
        }

        serveEquivocated = true
        await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(CatalogClientError)
        expect(protocolFailures).toHaveLength(1)
        expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
        expect(cachedPageIndicesViaSession(client, dirId, 2)).toEqual([])
      } finally {
        session.cancel()
        client.close()
      }
    }

    try {
      await runEquivocationCase('fork-splice')
      await runEquivocationCase('page-count-mutation')
      await runEquivocationCase('omitted-count-mutation')
      await runEquivocationCase('post-full-eviction-page0')
    } finally {
      fixture.close()
    }
  })

  it('intercepts same-generation chain violations during non-polluting scans when a neighbor is cached', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xbc)
    const generation = signedCatalogIdentity(0xcc)
    const forkA = await buildGenerationPages(fixture, dirId, generation, 3, { entrySeedBase: 0x10 })
    const forkB = await buildGenerationPages(fixture, dirId, generation, 3, { entrySeedBase: 0x50 })
    const protocolFailures: unknown[] = []
    let serveForkB = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => (serveForkB ? forkB : forkA)[request.pageIndex]!.object,
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await session.browsePage(dirId, 1)
      expect(peekCachedPageViaSession(client, dirId, 0)).toBeUndefined()
      expect(peekCachedPageViaSession(client, dirId, 1)?.pageIndex).toBe(1)

      serveForkB = true
      const delivered: number[] = []
      await expect(
        client.scanDirectoryUnordered(dirId, (page) => {
          delivered.push(page.pageIndex)
          return 'continue'
        }),
      ).rejects.toBeInstanceOf(CatalogClientError)
      // Cached page 1 was delivered before remote fetch; equivocated page 0 never reached the visitor.
      expect(delivered).toEqual([1])
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('catalog generation ledger binding and unified protocol violations', () => {
  it('invokes failProtocol when observedGenerations evicts a directory still retained in browseCache', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x91)
    const dirB = signedCatalogIdentity(0x92)
    const dirC = signedCatalogIdentity(0x93)
    const dirAGen1 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xa1), 2, { entrySeedBase: 0x10 })
    const dirAGen2 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xa2), 2, { entrySeedBase: 0x20 })
    const dirBPages = await buildGenerationPages(fixture, dirB, signedCatalogIdentity(0xa3), 1, { entrySeedBase: 0x30 })
    const dirCPages = await buildGenerationPages(fixture, dirC, signedCatalogIdentity(0xa4), 1, { entrySeedBase: 0x40 })
    const protocolFailures: unknown[] = []
    let serveDirAGen2 = false

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Retain only 1 page so dirA#1 evicts dirA#0 while staying in browseCache.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      // Tiny generation ledger so two non-polluting scans evict dirA from observedGenerations.
      maxObservedGenerations: 2,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) return dirBPages[request.pageIndex]!.object
          if (request.directoryId[0] === dirC[0]) return dirCPages[request.pageIndex]!.object
          return (serveDirAGen2 ? dirAGen2 : dirAGen1)[request.pageIndex]!.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })
    const coordinator = new CatalogBrowseCoordinator(fetcher)
    const dirAText = identityText(dirA, 'directory ID')

    try {
      await coordinator.browsePage(dirA, dirAText, 0)
      await coordinator.browsePage(dirA, dirAText, 1)
      expect(fetcher.state.peekPage(dirAText, 0)).toBeUndefined()
      expect(fetcher.state.peekPage(dirAText, 1)?.pageIndex).toBe(1)

      // Non-polluting unordered scans evict dirA from observedGenerations without touching browseCache.
      await streamDirectoryPagesUnordered(fetcher, dirB, identityText(dirB, 'directory ID'), () => 'continue')
      await streamDirectoryPagesUnordered(fetcher, dirC, identityText(dirC, 'directory ID'), () => 'continue')
      expect(fetcher.state.peekPage(dirAText, 1)?.pageIndex).toBe(1)

      // Refetching evicted dirA#0 under gen2 must failProtocol instead of split-braining with browseCache.
      serveDirAGen2 = true
      await expect(coordinator.browsePage(dirA, dirAText, 0)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(fetcher.state.peekPage(dirAText, 1)).toBeUndefined()
    } finally {
      fetcher.close(new DOMException('test closed', 'AbortError'))
      fixture.close()
    }
  })

  it('invokes failProtocol when observedGenerations evicts a cursor-only browseCache directory', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x94)
    const dirB = signedCatalogIdentity(0x95)
    const dirC = signedCatalogIdentity(0x96)
    const dirAGen1 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xa5), 2, { entrySeedBase: 0x10 })
    const dirAGen2 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xa6), 2, { entrySeedBase: 0x20 })
    const dirBPages = await buildGenerationPages(fixture, dirB, signedCatalogIdentity(0xa7), 1, { entrySeedBase: 0x30 })
    const dirCPages = await buildGenerationPages(fixture, dirC, signedCatalogIdentity(0xa8), 1, { entrySeedBase: 0x40 })
    const protocolFailures: unknown[] = []
    let serveDirAGen2 = false

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Page charge (~1.7 KiB) exceeds maxBytes (512 B), so browseCache retains only the parked cursor.
      browseCacheLimits: { maxBytes: 512, maxCursors: 2 },
      maxObservedGenerations: 2,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) return dirBPages[request.pageIndex]!.object
          if (request.directoryId[0] === dirC[0]) return dirCPages[request.pageIndex]!.object
          return (serveDirAGen2 ? dirAGen2 : dirAGen1)[request.pageIndex]!.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })
    const coordinator = new CatalogBrowseCoordinator(fetcher)
    const dirAText = identityText(dirA, 'directory ID')

    try {
      await coordinator.browsePage(dirA, dirAText, 0)
      expect(fetcher.state.peekPage(dirAText, 0)).toBeUndefined()

      await streamDirectoryPagesUnordered(fetcher, dirB, identityText(dirB, 'directory ID'), () => 'continue')
      await streamDirectoryPagesUnordered(fetcher, dirC, identityText(dirC, 'directory ID'), () => 'continue')

      serveDirAGen2 = true
      await expect(coordinator.browsePage(dirA, dirAText, 0)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      fetcher.close(new DOMException('test closed', 'AbortError'))
      fixture.close()
    }
  })

  it('refreshes observedGenerations recency on browseCache read hits without perturbing read-only peeks', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x97)
    const dirB = signedCatalogIdentity(0x98)
    const dirC = signedCatalogIdentity(0x99)
    const dirD = signedCatalogIdentity(0x9a)
    const dirAGen1 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xa9), 1, { entrySeedBase: 0x10 })
    const dirAGen2 = await buildGenerationPages(fixture, dirA, signedCatalogIdentity(0xaa), 1, { entrySeedBase: 0x20 })
    const dirBGen1 = await buildGenerationPages(fixture, dirB, signedCatalogIdentity(0xab), 1, { entrySeedBase: 0x30 })
    const dirBGen2 = await buildGenerationPages(fixture, dirB, signedCatalogIdentity(0xac), 1, { entrySeedBase: 0x40 })
    const dirCPages = await buildGenerationPages(fixture, dirC, signedCatalogIdentity(0xad), 1, { entrySeedBase: 0x50 })
    const dirDPages = await buildGenerationPages(fixture, dirD, signedCatalogIdentity(0xae), 1, { entrySeedBase: 0x60 })
    const dirAText = identityText(dirA, 'directory ID')
    const dirBText = identityText(dirB, 'directory ID')

    const runScenario = async (mode: 'read-hit' | 'peek-only') => {
      const protocolFailures: unknown[] = []
      let serveGen2 = false
      const fetcher = new CatalogPageFetcher({
        descriptor: fixture.descriptor,
        store: new MemoryCatalogPageStore(),
        // Holds at most 1 page in browseCache so dirD evicts dirA completely.
        browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
        maxObservedGenerations: 3,
        operations: {
          fetchPage: async (request) => {
            if (request.directoryId[0] === dirA[0]) return (serveGen2 ? dirAGen2 : dirAGen1)[0]!.object
            if (request.directoryId[0] === dirB[0]) return (serveGen2 ? dirBGen2 : dirBGen1)[0]!.object
            if (request.directoryId[0] === dirC[0]) return dirCPages[0]!.object
            return dirDPages[0]!.object
          },
          failProtocol: async (reason) => {
            protocolFailures.push(reason)
          },
        },
      })
      const coordinator = new CatalogBrowseCoordinator(fetcher)
      try {
        // Cache dirA (slot 1), scan dirB non-polluting (slot 2) -> observed order: [dirA, dirB]; browseCache: [dirA].
        await coordinator.browsePage(dirA, dirAText, 0)
        await streamDirectoryPagesUnordered(fetcher, dirB, dirBText, () => 'continue')
        if (mode === 'read-hit') {
          // Interactive read hit promotes dirA -> observed order: [dirB, dirA].
          await coordinator.browsePage(dirA, dirAText, 0)
        } else {
          // Read-only probes must NOT promote dirA -> observed order stays [dirA, dirB].
          expect(fetcher.state.peekPage(dirAText, 0)?.pageIndex).toBe(0)
          expect(fetcher.state.cachedBrowsePages(dirAText)).toHaveLength(1)
        }

        // Fill remaining slot with dirC, then browse dirD to evict dirA from browseCache and evict oldest ledger entry.
        await streamDirectoryPagesUnordered(fetcher, dirC, identityText(dirC, 'directory ID'), () => 'continue')
        await coordinator.browsePage(dirD, identityText(dirD, 'directory ID'), 0)
        expect(fetcher.state.peekPage(dirAText, 0)).toBeUndefined()

        serveGen2 = true
        if (mode === 'read-hit') {
          await expect(coordinator.browsePage(dirA, dirAText, 0)).rejects.toBeInstanceOf(CatalogClientError)
          expect(protocolFailures).toHaveLength(1)
          expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
        } else {
          // dirA was evicted first because peek did not refresh recency, whereas dirB stayed pinned in the ledger.
          await expect(coordinator.browsePage(dirB, dirBText, 0)).rejects.toBeInstanceOf(CatalogClientError)
          expect(protocolFailures).toHaveLength(1)
          expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
        }
      } finally {
        fetcher.close(new DOMException('test closed', 'AbortError'))
      }
    }

    try {
      await runScenario('read-hit')
      await runScenario('peek-only')
    } finally {
      fixture.close()
    }
  })

  it('routes direct ProtocolViolationError and commit authenticated-ownership faults to failProtocol while honoring abort precedence', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x9b)
    const pages = await buildGenerationPages(fixture, dirId, signedCatalogIdentity(0xaf), 1)

    // 1. CborError thrown directly by operations.fetchPage invokes failProtocol once.
    const wireFailures: unknown[] = []
    const wireCborError = new CborError('Malformed catalog result envelope')
    const wireClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async () => {
          throw wireCborError
        },
        failProtocol: async (reason) => {
          wireFailures.push(reason)
        },
      },
    })
    try {
      await expect(wireClient.loadDirectory(dirId)).rejects.toBeInstanceOf(CatalogClientError)
      expect(wireFailures).toEqual([wireCborError])
    } finally {
      wireClient.close()
    }

    // 2. Late CborError after AbortSignal is already aborted rejects with AbortError and never invokes failProtocol.
    const abortFailures: unknown[] = []
    const fetchStarted = deferred<void>()
    const releaseLateCbor = deferred<void>()
    const abortClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async () => {
          fetchStarted.resolve()
          await releaseLateCbor.promise
          throw wireCborError
        },
        failProtocol: async (reason) => {
          abortFailures.push(reason)
        },
      },
    })
    const abortController = new AbortController()
    try {
      const pending = abortClient.loadDirectory(dirId, { signal: abortController.signal })
      await fetchStarted.promise
      abortController.abort(new DOMException('cancelled by caller', 'AbortError'))
      await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
      releaseLateCbor.resolve()
      await Promise.resolve()
      await Promise.resolve()
      expect(abortFailures).toEqual([])
    } finally {
      abortClient.close()
    }

    // 3. Authenticated-ownership CatalogPageStoreError raised in commit() triggers failProtocol without manual wrapping.
    const commitFailures: unknown[] = []
    const ownershipError = new CatalogPageStoreError('authenticated-ownership', 'Commit detected cross-directory collision')
    const innerStore = new MemoryCatalogPageStore()
    const commitFailingStore: CatalogPageStore = {
      loadDirectory: (id) => innerStore.loadDirectory(id),
      loadFailure: (id) => innerStore.loadFailure(id),
      loadPage: (dir, index) => innerStore.loadPage(dir, index),
      nodeOwner: (id) => innerStore.nodeOwner(id),
      begin: (id): CatalogDirectoryStaging => {
        const staging = innerStore.begin(id)
        return {
          stage: (page: CatalogPage) => staging.stage(page),
          commit: () => {
            throw ownershipError
          },
          abort: () => staging.abort(),
        }
      },
      storeFailure: (cached) => innerStore.storeFailure(cached),
      clearFailure: (id) => innerStore.clearFailure(id),
      close: () => innerStore.close(),
    }
    const commitClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: commitFailingStore,
      operations: {
        fetchPage: async () => pages[0]!.object,
        failProtocol: async (reason) => {
          commitFailures.push(reason)
        },
      },
    })
    try {
      await expect(commitClient.loadDirectory(dirId)).rejects.toBeInstanceOf(CatalogClientError)
      expect(commitFailures).toEqual([ownershipError])
    } finally {
      commitClient.close()
      fixture.close()
    }
  })
})
