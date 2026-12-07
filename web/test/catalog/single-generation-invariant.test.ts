import { describe, expect, it } from 'vitest'

import { CatalogClient, CatalogClientError } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import type { CatalogEntry } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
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
})
