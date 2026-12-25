import { describe, expect, it } from 'vitest'

import {
  catalogBrowsePageCharge,
  DEFAULT_BROWSE_CACHE_MAX_BYTES,
} from '../../src/catalog/browse-cache'
import { CatalogClient, CatalogClientError } from '../../src/catalog/client'
import { catalogPageMetadataCharge, MemoryCatalogPageStore } from '../../src/catalog/page-store'
import {
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogEntry,
  type CatalogPage,
} from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import {
  cachedPageIndicesViaSession,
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

function makeSyntheticEntry(seed: number, name: string): CatalogEntry {
  const id = new Uint8Array(16)
  id[0] = (seed & 0xff) || 1
  id[1] = (seed >> 8) & 0xff
  id[15] = 1
  return {
    kind: 'file',
    id,
    idText: encodeBase64Url(id),
    name,
    expectedSize: 1024n,
  }
}

function makeSyntheticPage(entryCount: number, encodedBytes: number): CatalogPage {
  const shareInstance = signedCatalogIdentity(1)
  const directoryId = signedCatalogIdentity(2)
  const generation = signedCatalogIdentity(3)
  return {
    shareInstance,
    directoryId,
    directoryIdText: encodeBase64Url(directoryId),
    generation,
    generationText: encodeBase64Url(generation),
    pageIndex: 0,
    pageCount: 1,
    terminal: true,
    previousCommitment: new Uint8Array(32),
    entries: Array.from({ length: entryCount }, (_, index) => makeSyntheticEntry(index + 1, `photo-${index}.jpg`)),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes,
  }
}

async function sealFileSeries(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  options: {
    readonly prefix: string
    readonly seedBase: number
    readonly injectOnPage?: {
      readonly pageIndex: number
      readonly entry: { readonly kind: 'directory'; readonly id: Uint8Array<ArrayBuffer>; readonly name: string }
    }
  },
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const fileId = new Uint8Array(16)
    fileId[0] = ((options.seedBase + pageIndex) & 0xff) || 1
    fileId[1] = (options.seedBase >> 8) & 0xff
    fileId[2] = pageIndex & 0xff
    fileId[15] = 1
    const entries: Array<
      | { readonly kind: 'file'; readonly id: Uint8Array<ArrayBuffer>; readonly name: string; readonly expectedSize: bigint }
      | { readonly kind: 'directory'; readonly id: Uint8Array<ArrayBuffer>; readonly name: string }
    > = [{
      kind: 'file',
      id: fileId,
      name: `${options.prefix}-${String(pageIndex).padStart(3, '0')}.bin`,
      expectedSize: BigInt((pageIndex + 1) * 10),
    }]
    if (options.injectOnPage?.pageIndex === pageIndex) {
      entries.push(options.injectOnPage.entry)
    }
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      entries,
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

describe('browse cache memory accounting and capacity', () => {
  it('charges decoded browse pages without CatalogPageStore ownership index overhead and supports 100+ full pages', () => {
    expect(DEFAULT_BROWSE_CACHE_MAX_BYTES).toBe(16 * 1024 * 1024)

    const typicalFullPage = makeSyntheticPage(CATALOG_PAGE_ENTRIES, 14 * 1024)
    const browseTypical = catalogBrowsePageCharge(typicalFullPage)
    const storeTypical = catalogPageMetadataCharge(typicalFullPage)
    expect(browseTypical).toBeLessThan(storeTypical)
    expect(Math.floor(DEFAULT_BROWSE_CACHE_MAX_BYTES / browseTypical)).toBeGreaterThanOrEqual(140)

    const maxPayloadFullPage = makeSyntheticPage(CATALOG_PAGE_ENTRIES, MAX_CATALOG_PAYLOAD_BYTES)
    const browseMax = catalogBrowsePageCharge(maxPayloadFullPage)
    const storeMax = catalogPageMetadataCharge(maxPayloadFullPage)
    expect(browseMax).toBeLessThan(storeMax)
    expect(Math.floor(DEFAULT_BROWSE_CACHE_MAX_BYTES / browseMax)).toBeGreaterThanOrEqual(80)

    expect(() => catalogBrowsePageCharge(makeSyntheticPage(1, 0))).toThrow(RangeError)
    expect(() => catalogBrowsePageCharge(makeSyntheticPage(1, MAX_CATALOG_PAYLOAD_BYTES + 1))).toThrow(RangeError)
  })

  it('retains 120 small directories in 0 RTT under default browse cache limits', async () => {
    const fixture = createSignedCatalogFixture()
    const dirIds: Uint8Array<ArrayBuffer>[] = []
    const dirPages = new Map<string, SealedCatalogPage>()
    for (let index = 0; index < 120; index += 1) {
      const id = new Uint8Array(16)
      id[0] = (index % 250) + 1
      id[1] = Math.floor(index / 250) + 1
      id[15] = 0x22
      const gen = new Uint8Array(16)
      gen[0] = (index % 250) + 1
      gen[1] = 0x44
      gen[15] = 1
      const entryId = new Uint8Array(16)
      entryId[0] = (index % 250) + 1
      entryId[1] = 0x66
      entryId[15] = 1
      const sealed = await fixture.sealPage({
        directoryId: id,
        generation: gen,
        pageIndex: 0,
        pageCount: 1,
        previousCommitment: new Uint8Array(32),
        entries: [{ kind: 'file', id: entryId, name: `item-${index}.txt`, expectedSize: 32n }],
      })
      dirIds.push(id)
      dirPages.set(encodeBase64Url(id), sealed)
    }

    let fetchCount = 0
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetchCount += 1
          return dirPages.get(encodeBase64Url(request.directoryId))!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      for (const id of dirIds) {
        await session.browsePage(id, 0)
      }
      expect(fetchCount).toBe(120)

      // Revisiting every small directory stays strictly 0 RTT (previously evicted after 64 dirs).
      fetchCount = 0
      for (const id of dirIds) {
        const page = await session.browsePage(id, 0)
        expect(page.pageIndex).toBe(0)
      }
      expect(fetchCount).toBe(0)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('non-polluting pipelined selection shape scanning', () => {
  it('re-scans an evicted wide ancestor concurrently without polluting the browse LRU or evicting the active subfolder', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const homeId = signedCatalogIdentity(0x11)
    const subId = signedCatalogIdentity(0x12)
    const distractorAId = signedCatalogIdentity(0x13)
    const distractorBId = signedCatalogIdentity(0x14)
    const distractorCId = signedCatalogIdentity(0x15)
    const photoAId = signedCatalogIdentity(0x16)
    const photoBId = signedCatalogIdentity(0x17)

    const rootPage = await fixture.sealPage({
      directoryId: rootId,
      generation: signedCatalogIdentity(0x21),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'directory', id: homeId, name: 'Home' }],
    })
    const homePages = await sealFileSeries(fixture, homeId, signedCatalogIdentity(0x22), 14, {
      prefix: 'home',
      seedBase: 0x300,
      injectOnPage: { pageIndex: 12, entry: { kind: 'directory', id: subId, name: 'home-012_SubFolder' } },
    })
    const subPages = await Promise.all([
      fixture.sealPage({
        directoryId: subId,
        generation: signedCatalogIdentity(0x23),
        pageIndex: 0,
        pageCount: 2,
        previousCommitment: new Uint8Array(32),
        entries: [{ kind: 'file', id: photoAId, name: 'photo-a.jpg', expectedSize: 120n }],
      }),
    ])
    const subPage1 = await fixture.sealPage({
      directoryId: subId,
      generation: signedCatalogIdentity(0x23),
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: subPages[0]!.commitment,
      entries: [{ kind: 'file', id: photoBId, name: 'photo-b.jpg', expectedSize: 280n }],
    })
    const allSubPages = [subPages[0]!, subPage1]
    const distractorA = await sealFileSeries(fixture, distractorAId, signedCatalogIdentity(0x24), 1, { prefix: 'da', seedBase: 0x400 })
    const distractorB = await sealFileSeries(fixture, distractorBId, signedCatalogIdentity(0x25), 1, { prefix: 'db', seedBase: 0x410 })
    const distractorC = await sealFileSeries(fixture, distractorCId, signedCatalogIdentity(0x26), 1, { prefix: 'dc', seedBase: 0x420 })

    const rootIdText = encodeBase64Url(rootId)
    const homeIdText = encodeBase64Url(homeId)
    const subIdText = encodeBase64Url(subId)
    const distractorAText = encodeBase64Url(distractorAId)
    const distractorBText = encodeBase64Url(distractorBId)

    const fetched: string[] = []
    let inFlight = 0
    let maxInFlight = 0
    // Cache holds ~5 single-entry pages (~1.7 KiB each): enough for root + SubFolder (2 pages) + matched ancestor page,
    // but far smaller than Home's 14 pages so naive browsePage scanning would wipe SubFolder.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 9_000, maxCursors: 4 },
      operations: {
        fetchPage: async (request) => {
          const dirText = encodeBase64Url(request.directoryId)
          fetched.push(`${dirText}#${request.pageIndex}`)
          inFlight += 1
          maxInFlight = Math.max(maxInFlight, inFlight)
          await Promise.resolve()
          try {
            if (dirText === rootIdText) return rootPage.object
            if (dirText === homeIdText) return homePages[request.pageIndex]!.object
            if (dirText === subIdText) return allSubPages[request.pageIndex]!.object
            if (dirText === distractorAText) return distractorA[0]!.object
            if (dirText === distractorBText) return distractorB[0]!.object
            return distractorC[0]!.object
          } finally {
            inFlight -= 1
          }
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(rootId, 0)
      for (let pageIndex = 0; pageIndex <= 12; pageIndex += 1) {
        await session.browsePage(homeId, pageIndex)
      }
      // Browse distractors and both pages of SubFolder so every Home page is evicted while SubFolder stays hot.
      await session.browsePage(distractorAId, 0)
      await session.browsePage(distractorBId, 0)
      await session.browsePage(distractorCId, 0)
      const subPage0Loaded = await session.browsePage(subId, 0)
      const subPage1Loaded = await session.browsePage(subId, 1)
      expect(cachedPageIndicesViaSession(client, homeId, 14)).toEqual([])
      expect(cachedPageIndicesViaSession(client, subId, 2)).toEqual([0, 1])

      fetched.length = 0
      maxInFlight = 0
      const policy = new SelectionPolicy(false)
      const subAncestry = [rootIdText, homeIdText, subIdText]
      policy.set(subPage0Loaded.entries[0]!, subAncestry, true)

      const firstShape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(firstShape).toEqual({
        kind: 'single-file',
        file: subPage0Loaded.entries[0]!,
        sourcePath: ['Home', 'home-012_SubFolder', 'photo-a.jpg'],
        exactBytes: 120n,
      })
      // Uncached Home pages were pipelined concurrently rather than strictly serial.
      expect(maxInFlight).toBeGreaterThan(1)
      // SubFolder stayed hot in browse LRU (never evicted or re-fetched by scanning Home).
      expect(fetched.some(key => key.startsWith(`${subIdText}#`))).toBe(false)
      expect(cachedPageIndicesViaSession(client, subId, 2)).toEqual([0, 1])
      // Non-polluting scan never wrote scanned Home pages into the browse LRU.
      expect(cachedPageIndicesViaSession(client, homeId, 14)).toEqual([])

      // Toggling a second checkbox in SubFolder still reads SubFolder from cache with 0 SubFolder RPCs.
      fetched.length = 0
      policy.set(subPage1Loaded.entries[0]!, subAncestry, true)
      const secondShape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(secondShape).toEqual({
        kind: 'tree',
        suggestedName: 'home-012_SubFolder',
        rootPath: ['Home', 'home-012_SubFolder'],
        knownFileCount: 2,
        knownDirectoryCount: 0,
        knownPathBytes: 60,
        knownBytes: 400n,
        complete: true,
      })
      expect(fetched.some(key => key.startsWith(`${subIdText}#`))).toBe(false)
      expect(cachedPageIndicesViaSession(client, subId, 2)).toEqual([0, 1])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps the store open until an in-flight scanDirectoryUnordered settles on close and handles protocol violations cleanly', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x51)
    const dirB = signedCatalogIdentity(0x52)
    const pagesA = await sealFileSeries(fixture, dirA, signedCatalogIdentity(0x61), 2, { prefix: 'a', seedBase: 0x600 })
    const pagesB = await sealFileSeries(fixture, dirB, signedCatalogIdentity(0x62), 1, { prefix: 'b', seedBase: 0x620 })

    // Part 1: loadDirectory commit and concurrent scanDirectoryUnordered share wire flights without polluting browse LRU.
    const scanPage0Started = deferred<void>()
    const releaseScanPage0 = deferred<void>()
    let page0CallsA = 0
    const clientA = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Single-page budget (~1.7 KiB/page) ensures any scan cache write for dirA would evict dirB.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) return pagesB[0]!.object
          if (request.pageIndex === 0) {
            page0CallsA += 1
            if (page0CallsA === 1) {
              scanPage0Started.resolve()
              await releaseScanPage0.promise
            }
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const sessionA = clientA.createBrowseSession()
    try {
      const scanA = clientA.scanDirectoryUnordered(dirA, () => 'stop')
      await scanPage0Started.promise
      const loadA = clientA.loadDirectory(dirA)
      await sessionA.browsePage(dirB, 0)

      releaseScanPage0.resolve()
      await Promise.all([scanA, loadA])

      // Deduplicated page-0 RPC and dirB remains cached because dirA committed cleanly without browse LRU churn.
      expect(page0CallsA).toBe(1)
      expect(peekCachedPageViaSession(clientA, dirB, 0)?.pageIndex).toBe(0)
      expect(cachedPageIndicesViaSession(clientA, dirA, 2)).toEqual([0, 1])
    } finally {
      sessionA.cancel()
      clientA.close()
    }

    // Part 2: client.close() waits for an in-flight scanDirectoryUnordered before closing store.
    const closeScanStarted = deferred<void>()
    const releaseCloseScan = deferred<Uint8Array<ArrayBuffer>>()
    const baseStore = new MemoryCatalogPageStore()
    let storeClosed = false
    const storeClosedGate = deferred<void>()
    const originalClose = baseStore.close.bind(baseStore)
    baseStore.close = () => {
      storeClosed = true
      originalClose()
      storeClosedGate.resolve()
    }

    const clientB = new CatalogClient({
      descriptor: fixture.descriptor,
      store: baseStore,
      operations: {
        fetchPage: async () => {
          closeScanStarted.resolve()
          return releaseCloseScan.promise
        },
      },
    })

    const scanPromise = clientB.scanDirectoryUnordered(dirB, () => 'continue')
    await closeScanStarted.promise
    clientB.close()
    expect(storeClosed).toBe(false)

    releaseCloseScan.resolve(pagesB[0]!.object)
    await expect(scanPromise).rejects.toMatchObject({ name: 'AbortError' })
    await storeClosedGate.promise
    expect(storeClosed).toBe(true)

    // Part 3: protocol violations during scanDirectoryUnordered fail the protocol cleanly.
    let failedProtocol = false
    const badPage = await fixture.sealPage({
      directoryId: dirB,
      generation: signedCatalogIdentity(0x63),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0x71), name: 'b.txt', expectedSize: 1n },
        { kind: 'file', id: signedCatalogIdentity(0x72), name: 'a.txt', expectedSize: 1n },
      ],
    })
    const clientC = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async () => badPage.object,
        failProtocol: async () => {
          failedProtocol = true
        },
      },
    })
    try {
      await expect(clientC.scanDirectoryUnordered(dirB, () => 'continue')).rejects.toBeInstanceOf(CatalogClientError)
      expect(failedProtocol).toBe(true)
    } finally {
      clientC.close()
      fixture.close()
    }
  })

  it('delivers sparse cached pages first in 0 RTT via scanDirectoryUnordered without duplicating pages', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x81)
    const dirB = signedCatalogIdentity(0x82)
    const pagesA = await sealFileSeries(fixture, dirA, signedCatalogIdentity(0x91), 4, { prefix: 'sparse', seedBase: 0x700 })
    const pagesB = await sealFileSeries(fixture, dirB, signedCatalogIdentity(0x92), 3, { prefix: 'commit', seedBase: 0x720 })

    const loadBStarted = deferred<void>()
    const releaseLoadB = deferred<void>()
    let holdDirBPage0 = false
    const fetchedA: number[] = []
    const fetchedB: number[] = []

    // Fits ~2 single-entry pages (~3.4 KiB) so browsing 0..3 of dirA evicts 0..1 and retains sparse [2, 3].
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      maximumConcurrentLoads: 1,
      browseCacheLimits: { maxBytes: 4_000, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            fetchedA.push(request.pageIndex)
            return pagesA[request.pageIndex]!.object
          }
          fetchedB.push(request.pageIndex)
          if (holdDirBPage0 && request.pageIndex === 0) {
            loadBStarted.resolve()
            await releaseLoadB.promise
          }
          return pagesB[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      for (let pageIndex = 0; pageIndex < 4; pageIndex += 1) {
        await session.browsePage(dirA, pageIndex)
      }
      expect(cachedPageIndicesViaSession(client, dirA, 4)).toEqual([2, 3])

      // 1. Unordered scan early-stop on sparse cached page takes 0 RPCs.
      fetchedA.length = 0
      const earlySeen: number[] = []
      await client.scanDirectoryUnordered(dirA, page => {
        earlySeen.push(page.pageIndex)
        return page.pageIndex === 2 ? 'stop' : 'continue'
      })
      expect(earlySeen).toEqual([2])
      expect(fetchedA).toEqual([])

      // 2. Full unordered scan yields cached [2, 3] first, fetches only missing [0, 1], and never duplicates pages.
      const fullSeen: number[] = []
      await client.scanDirectoryUnordered(dirA, page => {
        fullSeen.push(page.pageIndex)
        return 'continue'
      })
      expect(fullSeen).toEqual([2, 3, 0, 1])
      expect(fetchedA).toEqual([0, 1])

      // 3. Concurrent loadDirectory commit while scanDirectoryUnordered waits for primary admission delivers remaining
      // committed pages without duplicating the already-delivered sparse cached page.
      await session.browsePage(dirB, 2)
      expect(cachedPageIndicesViaSession(client, dirB, 3)).toEqual([1, 2])

      fetchedB.length = 0
      holdDirBPage0 = true
      const loadB = client.loadDirectory(dirB)
      await loadBStarted.promise

      const commitSeen: number[] = []
      const queuedScan = client.scanDirectoryUnordered(dirB, page => {
        commitSeen.push(page.pageIndex)
        return 'continue'
      })
      // Sparse cached pages [1, 2] were delivered synchronously before queueing behind loadB.
      expect(commitSeen).toEqual([1, 2])

      releaseLoadB.resolve()
      await loadB
      await queuedScan
      expect(commitSeen).toEqual([1, 2, 0])
      // Only loadB fetched missing page 0; queuedScan woke up to committed storage with 0 extra RPCs.
      expect(fetchedB).toEqual([0])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('bounded browse-cache retention during flat-root shape probing', () => {
  it('retains probed pages of 2-4 page flat roots in browseCache so pagination, offer refresh, and loadDirectory take 0 RTT', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const rootPages = await sealFileSeries(fixture, rootId, signedCatalogIdentity(0xa1), 4, {
      prefix: 'photo',
      seedBase: 0x800,
    })

    const store = new MemoryCatalogPageStore()
    const fetched: number[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          return rootPages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Simulate real share open: page 0 renders first (1 RTT) and kicks off page-1 prefetch.
      const page0 = await session.browsePage(rootId, 0)
      expect(page0.pageIndex).toBe(0)

      const wholeShare = new SelectionPolicy(true).snapshot()
      const shape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        wholeShare,
        new AbortController().signal,
      )
      expect(shape).toEqual({
        kind: 'tree',
        suggestedName: 'windshare-download',
        rootPath: [],
        knownFileCount: 4,
        knownDirectoryCount: 0,
        knownPathBytes: 52,
        knownBytes: 100n,
        complete: true,
      })

      // Pages remain in the evictable browse cache, not pinned in committed transfer storage.
      expect(store.loadDirectory(rootIdText)).toBeUndefined()
      expect(cachedPageIndicesViaSession(client, rootId, 4)).toEqual([0, 1, 2, 3])
      // Each of the 4 pages was fetched over the wire exactly once.
      expect([...fetched].sort((a, b) => a - b)).toEqual([0, 1, 2, 3])

      // Subsequent pagination, offer refresh (e.g. reconnect / selection toggle), and Download All take 0 RPCs.
      fetched.length = 0
      expect((await session.browsePage(rootId, 2)).pageIndex).toBe(2)
      expect((await session.browsePage(rootId, 3)).pageIndex).toBe(3)
      const refreshedShape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        wholeShare,
        new AbortController().signal,
      )
      expect(refreshedShape).toEqual(shape)
      const committed = await client.loadDirectory(rootId)
      expect(committed.pageCount).toBe(4)
      expect(committed.entryCount).toBe(4)
      expect(fetched).toEqual([])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps >4-page roots and unselected small ancestors strictly non-polluting under cacheSmallDirectory', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId

    // 1. A 5-page selected root whose early pages are excluded scans all 5 pages without populating browseCache.
    const widePages = await sealFileSeries(fixture, rootId, signedCatalogIdentity(0xb1), 5, {
      prefix: 'wide',
      seedBase: 0x900,
    })
    const wideClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => widePages[request.pageIndex]!.object,
      },
    })
    const wideSession = wideClient.createBrowseSession()
    try {
      const firstPage = await wideSession.browsePage(rootId, 0)
      // Stop page-1 prefetch so we observe only what inspectSelectionShape itself caches.
      wideSession.cancel()
      const policy = new SelectionPolicy(true)
      // Exclude pages 0..3 entries so probe must read past page 0 all the way to page 4.
      const exclusions: CatalogEntry[] = []
      await wideClient.scanDirectoryUnordered(rootId, page => {
        if (page.pageIndex < 4) exclusions.push(...page.entries)
        return 'continue'
      })
      for (const entry of exclusions) {
        policy.set(entry, [rootIdText], false)
      }
      expect(firstPage.pageIndex).toBe(0)
      const shape = await inspectSelectionShape(
        fixture.descriptor,
        wideClient,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(shape.kind).toBe('single-file')
      // Only page 0 (from browsePage) stays cached; wide root scan never cached pages 1..4.
      expect(cachedPageIndicesViaSession(wideClient, rootId, 5)).toEqual([0])

      // Direct cacheSmallDirectory scans still keep >4-page directories strictly non-polluting.
      await wideClient.scanDirectoryUnordered(rootId, () => 'continue', { cacheSmallDirectory: true })
      expect(cachedPageIndicesViaSession(wideClient, rootId, 5)).toEqual([0])
    } finally {
      wideSession.cancel()
      wideClient.close()
    }

    // 2. Even a 3-page (<= 4) unselected ancestor stays strictly non-polluting so hot subfolders are never evicted.
    const smallFixture = createSignedCatalogFixture()
    const sRootId = smallFixture.descriptor.syntheticRoot
    const sRootIdText = smallFixture.descriptor.syntheticRootId
    const parentId = signedCatalogIdentity(0xc1)
    const parentIdText = encodeBase64Url(parentId)
    const subId = signedCatalogIdentity(0xc2)
    const subIdText = encodeBase64Url(subId)
    const photoId = signedCatalogIdentity(0xc3)

    const sRootPage = await smallFixture.sealPage({
      directoryId: sRootId,
      generation: signedCatalogIdentity(0xd1),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'directory', id: parentId, name: 'Parent' }],
    })
    const parentPages = await sealFileSeries(smallFixture, parentId, signedCatalogIdentity(0xd2), 3, {
      prefix: 'p',
      seedBase: 0xa00,
      injectOnPage: { pageIndex: 2, entry: { kind: 'directory', id: subId, name: 'p-002_Sub' } },
    })
    const subPage = await smallFixture.sealPage({
      directoryId: subId,
      generation: signedCatalogIdentity(0xd3),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: photoId, name: 'pic.jpg', expectedSize: 64n }],
    })

    // Cache fits ~2 single-entry pages: sRoot + subPage, so caching parent's 3 pages would evict subPage.
    const ancestorClient = new CatalogClient({
      descriptor: smallFixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 4_000, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          const dirText = encodeBase64Url(request.directoryId)
          if (dirText === sRootIdText) return sRootPage.object
          if (dirText === parentIdText) return parentPages[request.pageIndex]!.object
          return subPage.object
        },
      },
    })
    const ancestorSession = ancestorClient.createBrowseSession()
    try {
      await ancestorSession.browsePage(parentId, 0)
      await ancestorSession.browsePage(parentId, 1)
      await ancestorSession.browsePage(parentId, 2)
      await ancestorSession.browsePage(sRootId, 0)
      const loadedSub = await ancestorSession.browsePage(subId, 0)
      expect(cachedPageIndicesViaSession(ancestorClient, parentId, 3)).toEqual([])
      expect(cachedPageIndicesViaSession(ancestorClient, subId, 1)).toEqual([0])

      const policy = new SelectionPolicy(false)
      policy.set(loadedSub.entries[0]!, [sRootIdText, parentIdText, subIdText], true)
      const shape = await inspectSelectionShape(
        smallFixture.descriptor,
        ancestorClient,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(shape).toEqual({
        kind: 'single-file',
        file: loadedSub.entries[0]!,
        sourcePath: ['Parent', 'p-002_Sub', 'pic.jpg'],
        exactBytes: 64n,
      })
      // Subfolder stayed cached and unselected 3-page ancestor wrote 0 pages into browseCache.
      expect(cachedPageIndicesViaSession(ancestorClient, subId, 1)).toEqual([0])
      expect(cachedPageIndicesViaSession(ancestorClient, parentId, 3)).toEqual([])
    } finally {
      ancestorSession.cancel()
      ancestorClient.close()
      smallFixture.close()
      fixture.close()
    }
  })

  it('drops the redundant parked cursor when a cacheSmallDirectory scan finishes on an already-cached terminal page', async () => {
    const fixture = createSignedCatalogFixture()
    const smallDir = signedCatalogIdentity(0xe1)
    const evictA = signedCatalogIdentity(0xe2)
    const evictB = signedCatalogIdentity(0xe3)
    const smallPages = await sealFileSeries(fixture, smallDir, signedCatalogIdentity(0xf1), 3, {
      prefix: 'small',
      seedBase: 0xb00,
    })
    const evictAPage = await sealFileSeries(fixture, evictA, signedCatalogIdentity(0xf2), 1, {
      prefix: 'evict-a',
      seedBase: 0xb20,
    })
    const evictBPage = await sealFileSeries(fixture, evictB, signedCatalogIdentity(0xf3), 1, {
      prefix: 'evict-b',
      seedBase: 0xb30,
    })
    const smallFetched: number[] = []

    // Fits 2 single-entry pages (~3.4 KiB): reproduces prefix eviction while terminal page 2 stays cached.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 4_000, maxCursors: 4 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === evictA[0]) return evictAPage[0]!.object
          if (request.directoryId[0] === evictB[0]) return evictBPage[0]!.object
          smallFetched.push(request.pageIndex)
          return smallPages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Seed LRU as [page 0 (older), page 2 (newer)] with cursor@1.
      await session.browsePage(smallDir, 2)
      await session.browsePage(smallDir, 0)
      await session.browsePage(smallDir, 2)
      expect(cachedPageIndicesViaSession(client, smallDir, 3)).toEqual([0, 2])

      // cacheSmallDirectory scan fetches page 1 (evicting page 0 and parking cursor@2),
      // then hits skipIfCached on terminal page 2 and must clear cursor@2.
      await client.scanDirectoryUnordered(smallDir, () => 'continue', { cacheSmallDirectory: true })
      expect(cachedPageIndicesViaSession(client, smallDir, 3)).toEqual([1, 2])

      // Evict both remaining pages of smallDir with single-page dirs; without a leaked
      // cursor@2, browsing page 2 must rewind cleanly from page 0 instead of jumping directly to page 2.
      await session.browsePage(evictA, 0)
      await session.browsePage(evictB, 0)
      expect(cachedPageIndicesViaSession(client, smallDir, 3)).toEqual([])

      smallFetched.length = 0
      const page2 = await session.browsePage(smallDir, 2)
      expect(page2.pageIndex).toBe(2)
      expect([...smallFetched].sort((a, b) => a - b)).toEqual([0, 1, 2])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})
