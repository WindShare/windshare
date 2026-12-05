import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  DirectoryFailureError,
} from '../../src/catalog/client'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
} from '../../src/catalog/page-store'
import { encodeBase64Url } from '../../src/crypto/bytes'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from './signed-catalog-fixture'

async function buildPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  options: { readonly entrySeedBase?: number; readonly terminalOmittedCount?: bigint } = {},
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const seedBase = options.entrySeedBase ?? 0x80
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const entryId = new Uint8Array(16)
    entryId[0] = (seedBase + pageIndex) & 0xff
    entryId[1] = directoryId[0] ?? 1
    entryId[15] = pageIndex + 1
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount: pageIndex + 1 === pageCount ? (options.terminalOmittedCount ?? 0n) : 0n,
      entries: [{
        kind: 'file',
        id: entryId,
        name: `file-${String(pageIndex).padStart(4, '0')}.bin`,
        expectedSize: BigInt(pageIndex + 1),
      }],
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

function encodeRetryableFailure(
  shareInstance: Uint8Array<ArrayBuffer>,
  directoryId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
  retryAfterMs: bigint,
): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(encode(new Map<number, unknown>([
    [0, 2n],
    [1, shareInstance],
    [2, directoryId],
    [3, attemptId],
    [4, 0x2007n],
    [5, true],
    [6, retryAfterMs],
  ]), rfc8949EncodeOptions))
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((ok, fail) => {
    resolve = ok
    reject = fail
  })
  return { promise, resolve, reject }
}

describe('on-demand catalog browsing and bounded browse cache', () => {
  it('fetches only page 0 on initial browse, leaves committed store untouched, and propagates terminal omissions once reached', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x31)
    const dirIdText = encodeBase64Url(dirId)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x41), 4, {
      terminalOmittedCount: 3n,
    })
    const fetchedIndices: number[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      operations: {
        fetchPage: async (request) => {
          fetchedIndices.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      const page0 = await client.browsePage(dirId, 0)
      expect(fetchedIndices).toEqual([0])
      expect(page0.page.pageIndex).toBe(0)
      expect(page0.page.pageCount).toBe(4)
      expect(page0.omittedCount).toBeUndefined()
      await expect(store.loadDirectory(dirIdText)).resolves.toBeUndefined()

      // Cached page 0 returns without another RPC.
      const page0Again = await client.browsePage(dirId, 0)
      expect(fetchedIndices).toEqual([0])
      expect(page0Again.omittedCount).toBeUndefined()

      // Advancing to page 1 fetches only page 1; reaching terminal page 3 reveals exact omittedCount.
      const page1 = await client.browsePage(dirId, 1)
      expect(fetchedIndices).toEqual([0, 1])
      expect(page1.omittedCount).toBeUndefined()

      const page3 = await client.browsePage(dirId, 3)
      expect(fetchedIndices).toEqual([0, 1, 2, 3])
      expect(page3.page.terminal).toBe(true)
      expect(page3.omittedCount).toBe(3n)

      // Flipping back to cached page 0 now exposes the verified terminal omission count.
      const page0AfterTerminal = await client.browsePage(dirId, 0)
      expect(fetchedIndices).toEqual([0, 1, 2, 3])
      expect(page0AfterTerminal.omittedCount).toBe(3n)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('deduplicates concurrent prefetch and primary browse for the same page and keeps primary alive if prefetch aborts', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x32)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x42), 3)
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    const fetchedIndices: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetchedIndices.push(request.pageIndex)
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const prefetchAbort = new AbortController()
      const prefetchTask = client.prefetchPage(dirId, 1, { signal: prefetchAbort.signal })
      await page1Started.promise

      // Primary browse joins the in-flight prefetch RPC; cancelling prefetch must not cancel primary.
      const primaryPage1 = client.browsePage(dirId, 1)
      // Let primaryPage1 pass its initial store lookup microtasks and attach to the active flight.
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      prefetchAbort.abort(new DOMException('Prefetch cancelled', 'AbortError'))
      await prefetchTask

      releasePage1.resolve()
      const result = await primaryPage1
      expect(result.page.pageIndex).toBe(1)
      expect(fetchedIndices).toEqual([0, 1])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('yields speculative prefetch when pipeline slots are busy while keeping primary browse responsive', async () => {
    const fixture = createSignedCatalogFixture()
    const wideDir = signedCatalogIdentity(0x33)
    const browseDir = signedCatalogIdentity(0x34)
    const widePages = await buildPages(fixture, wideDir, signedCatalogIdentity(0x43), 8, { entrySeedBase: 0x10 })
    const browsePages = await buildPages(fixture, browseDir, signedCatalogIdentity(0x44), 3, { entrySeedBase: 0x60 })

    const wideSaturated = deferred<void>()
    const releaseWide = deferred<void>()
    let wideInFlight = 0
    const browseFetched: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === browseDir[0]) {
            browseFetched.push(request.pageIndex)
            return browsePages[request.pageIndex]!.object
          }
          if (request.pageIndex >= 1 && request.pageIndex <= 3) {
            wideInFlight += 1
            if (wideInFlight === 3) wideSaturated.resolve()
            await releaseWide.promise
          }
          return widePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(browseDir, 0)
      expect(browseFetched).toEqual([0])

      const wideLoad = client.loadDirectory(wideDir)
      await wideSaturated.promise

      // Speculative prefetch yields immediately while the 3 speculative slots are occupied.
      await client.prefetchPage(browseDir, 1)
      expect(browseFetched).toEqual([0])

      // Primary browse still succeeds immediately via the reserved primary slot.
      const page1 = await client.browsePage(browseDir, 1)
      expect(page1.page.pageIndex).toBe(1)
      expect(browseFetched).toEqual([0, 1])

      releaseWide.resolve()
      await wideLoad
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('hands off cached browse prefix to loadDirectory without re-fetching and preserves store rollback isolation', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x35)
    const dirB = signedCatalogIdentity(0x36)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x45), 5, {
      entrySeedBase: 0x10,
      terminalOmittedCount: 4n,
    })
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x46), 1, {
      entrySeedBase: 0x90,
      terminalOmittedCount: 1n,
    })

    const fetchedA: number[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            fetchedA.push(request.pageIndex)
            return pagesA[request.pageIndex]!.object
          }
          return pagesB[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirA, 0)
      await client.browsePage(dirA, 1)
      expect(fetchedA).toEqual([0, 1])

      // loadDirectory reuses cached pages 0..1 and fetches only pages 2..4.
      const committedA = await client.loadDirectory(dirA)
      expect(committedA.pageCount).toBe(5)
      expect(committedA.omittedCount).toBe(4n)
      expect(fetchedA).toEqual([0, 1, 2, 3, 4])

      // Once committed, browsePage serves directly from the store with exact omittedCount.
      const page0FromStore = await client.browsePage(dirA, 0)
      expect(page0FromStore.omittedCount).toBe(4n)
      expect(fetchedA).toEqual([0, 1, 2, 3, 4])
    } finally {
      client.close()
    }

    // Separate client with tight transfer budget: browsing page 0 of an oversized
    // directory must not prevent rollback when loadDirectory exceeds transfer budget.
    const tightStore = new MemoryCatalogPageStore({ maxEntries: 2, maxMetadataBytes: 1024 * 1024 })
    const tightClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: tightStore,
      operations: {
        fetchPage: async (request) => (
          request.directoryId[0] === dirA[0]
            ? pagesA[request.pageIndex]!.object
            : pagesB[request.pageIndex]!.object
        ),
      },
    })
    try {
      const browsedA0 = await tightClient.browsePage(dirA, 0)
      expect(browsedA0.page.pageIndex).toBe(0)

      await expect(tightClient.loadDirectory(dirA)).rejects.toSatisfy(
        (error: unknown) => error instanceof CatalogPageStoreError && error.kind === 'resource-limit' && !error.storeExhausted,
      )
      // Healthy sibling still commits because oversized dirA rolled back cleanly.
      const committedB = await tightClient.loadDirectory(dirB)
      expect(committedB.entryCount).toBe(1)
    } finally {
      tightClient.close()
      fixture.close()
    }
  })

  it('evicts old pages under bounded browse limits and rewinds cleanly without losing the parked forward cursor', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x37)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x47), 4)
    const fetched: number[] = []
    // Budget holds at most 1 page (~3.2 KiB per 1-entry page) so each advance evicts the prior page.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxDirs: 2, maxBytes: 4 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      await client.browsePage(dirId, 1)
      expect(fetched).toEqual([0, 1])

      // Page 0 was evicted by page 1, so browsing page 0 re-fetches page 0 only...
      const rewound0 = await client.browsePage(dirId, 0)
      expect(rewound0.page.pageIndex).toBe(0)
      expect(fetched).toEqual([0, 1, 0])

      // ...while the further-advanced cursor at nextPageIndex=2 was preserved, so page 2 takes 1 RPC!
      const page2 = await client.browsePage(dirId, 2)
      expect(page2.page.pageIndex).toBe(2)
      expect(fetched).toEqual([0, 1, 0, 2])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('reports cross-page sibling name collisions as protocol violations even during speculative prefetch', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x38)
    const generation = signedCatalogIdentity(0x48)
    const page0 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x91), name: 'README.txt' }],
    })
    const page1 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: page0.commitment,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x92), name: 'readme.txt' }],
    })

    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => (request.pageIndex === 0 ? page0.object : page1.object),
        failProtocol: async (reason) => { protocolFailures.push(reason) },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      // Prefetch swallows the rejection for the UI, but failProtocol must still fire.
      await client.prefetchPage(dirId, 1)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogClientError)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('persists retryable browse failures and clears them once an explicit retry succeeds', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x39)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x49), 2)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xaa),
      500n,
    )
    let nowMs = 1_000
    let shouldFail = true
    const store = new MemoryCatalogPageStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => nowMs,
      operations: {
        fetchPage: async (request) => {
          if (shouldFail) return failureObject
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await expect(client.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      // Cached failure blocks non-explicit retry and premature explicit retry.
      await expect(client.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(client.browsePage(dirId, 0, { explicitRetry: true })).rejects.toBeInstanceOf(DirectoryFailureError)

      nowMs = 2_000
      shouldFail = false
      const retried = await client.browsePage(dirId, 0, { explicitRetry: true })
      expect(retried.page.pageIndex).toBe(0)

      // The superseded failure was cleared, so a subsequent non-retry loadDirectory succeeds!
      const committed = await client.loadDirectory(dirId)
      expect(committed.pageCount).toBe(2)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('keeps the backing store open until a late browse fetch settles on client close', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x3a)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x4a), 1)
    const fetchStarted = deferred<void>()
    const lateFetch = deferred<Uint8Array<ArrayBuffer>>()
    const baseStore = new MemoryCatalogPageStore()
    let storeClosed = false
    const storeClosedGate = deferred<void>()
    const originalClose = baseStore.close.bind(baseStore)
    baseStore.close = () => {
      storeClosed = true
      originalClose()
      storeClosedGate.resolve()
    }

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: baseStore,
      operations: {
        fetchPage: async () => {
          fetchStarted.resolve()
          return lateFetch.promise
        },
      },
    })

    const pending = client.browsePage(dirId, 0)
    await fetchStarted.promise
    client.close()
    expect(storeClosed).toBe(false)

    lateFetch.resolve(pages[0]!.object)
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
    await storeClosedGate.promise
    expect(storeClosed).toBe(true)
    fixture.close()
  })
})
