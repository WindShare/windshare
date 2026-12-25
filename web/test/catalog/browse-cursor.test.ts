import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
  DirectoryFailureError,
} from '../../src/catalog/client'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
  type CatalogPageStore,
} from '../../src/catalog/page-store'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { SelectionPolicy } from '../../src/catalog/selection'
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

async function buildPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  options: { readonly entrySeedBase?: number; readonly omittedCount?: bigint } = {},
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const seedBase = options.entrySeedBase ?? 0x80
  const omittedCount = options.omittedCount ?? 0n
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
      omittedCount,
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
  it('fetches only page 0 with exact omittedCount immediately and leaves committed store untouched', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x31)
    const dirIdText = encodeBase64Url(dirId)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x41), 4, {
      omittedCount: 3n,
    })
    const fetchedIndices: number[] = []
    const store = new MemoryCatalogPageStore()
    const coordinator = createBrowseCoordinatorHarness({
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
      const page0 = await coordinator.browsePage(dirId, 0)
      expect(fetchedIndices).toEqual([0])
      expect(page0.pageIndex).toBe(0)
      expect(page0.pageCount).toBe(4)
      expect(page0.omittedCount).toBe(3n)
      expect(coordinator.peekCachedPage(dirId, 0)?.pageIndex).toBe(0)
      expect(coordinator.cachedPageIndices(dirId, 4)).toEqual([0])
      expect(store.loadDirectory(dirIdText)).toBeUndefined()

      // Cached page 0 returns without another RPC.
      const page0Again = await coordinator.browsePage(dirId, 0)
      expect(fetchedIndices).toEqual([0])
      expect(page0Again.omittedCount).toBe(3n)

      // Advancing to page 1 fetches only page 1; jumping to page 3 advances sequentially.
      const page1 = await coordinator.browsePage(dirId, 1)
      expect(fetchedIndices).toEqual([0, 1])
      expect(page1.omittedCount).toBe(3n)

      const page3 = await coordinator.browsePage(dirId, 3)
      expect(fetchedIndices).toEqual([0, 1, 2, 3])
      expect(page3.terminal).toBe(true)
      expect(page3.omittedCount).toBe(3n)
    } finally {
      coordinator.close()
      fixture.close()
    }
  })

  it('deduplicates concurrent prefetch and primary browse for the same page and keeps primary alive if prefetch aborts', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x32)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x42), 2)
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

    const session = client.createBrowseSession()
    const peerSession = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await page1Started.promise

      // Primary browse joins the in-flight session prefetch RPC; cancelling the session must not cancel primary.
      const primaryPage1 = peerSession.browsePage(dirId, 1)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      session.cancel(new DOMException('Prefetch cancelled', 'AbortError'))

      releasePage1.resolve()
      const result = await primaryPage1
      expect(result.pageIndex).toBe(1)
      expect(fetchedIndices).toEqual([0, 1])
    } finally {
      peerSession.cancel()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('detaches an aborted flight immediately so a rapid follow-up browse does not inherit a zombie AbortError', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x3b)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x4b), 3)
    const firstAttemptStarted = deferred<void>()
    const releaseStaleTransport = deferred<void>()
    let page1Attempts = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 1) {
            page1Attempts += 1
            if (page1Attempts === 1) {
              firstAttemptStarted.resolve()
              // Deliberately ignore AbortSignal until released to model slow transport cancellation.
              await releaseStaleTransport.promise
              return pages[1]!.object
            }
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await firstAttemptStarted.promise

      session.cancel(new DOMException('Superseded by explicit retry', 'AbortError'))

      // Immediate follow-up browse must launch a clean RPC instead of joining the aborted flight.
      const freshPage1 = await session.browsePage(dirId, 1)
      expect(freshPage1.pageIndex).toBe(1)
      expect(page1Attempts).toBe(2)

      releaseStaleTransport.resolve()
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('does not block a page 0 rewind behind an unrelated in-flight page 1 prefetch', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x3c)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x4c), 3)
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Hold at most 1 single-entry page (~1.7 KiB each) so advancing to page 1 evicts page 0.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 2) {
            page1Started.resolve()
            await releasePage1.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    const rewindSession = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await session.browsePage(dirId, 1) // Evicts page 0, parks cursor@2, and starts prefetching page 2.
      await page1Started.promise

      // Rewinding to evicted page 0 must complete immediately without waiting for page 2 prefetch.
      const rewound0 = await rewindSession.browsePage(dirId, 0)
      expect(rewound0.pageIndex).toBe(0)

      releasePage1.resolve()
    } finally {
      rewindSession.cancel()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('advances and rewinds cleanly instead of looping forever if a cached page is evicted mid-advance', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x3d)
    const dirB = signedCatalogIdentity(0x3e)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x4d), 3, { entrySeedBase: 0x10 })
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x4e), 1, { entrySeedBase: 0x50 })

    let evictOnPage1 = false
    const coordinatorRef: { current?: ReturnType<typeof createBrowseCoordinatorHarness> } = {}
    const coordinator = createBrowseCoordinatorHarness({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Hold at most 1 single-entry page (~1.7 KiB each) so browsing dirB evicts dirA's cached page 0.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0] && request.pageIndex === 1 && evictOnPage1) {
            evictOnPage1 = false
            // Concurrently fill the 1-page browse cache with dirB to evict dirA's cached page 0.
            await coordinatorRef.current!.browsePage(dirB, 0)
          }
          return request.directoryId[0] === dirA[0]
            ? pagesA[request.pageIndex]!.object
            : pagesB[request.pageIndex]!.object
        },
      },
    })
    coordinatorRef.current = coordinator

    try {
      await coordinator.browsePage(dirA, 0)
      evictOnPage1 = true
      const page2 = await coordinator.browsePage(dirA, 2)
      expect(page2.pageIndex).toBe(2)

      // Evicted early page rewinds cleanly without stalling.
      const rewound0 = await coordinator.browsePage(dirA, 0)
      expect(rewound0.pageIndex).toBe(0)
    } finally {
      coordinator.close()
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

    const session = client.createBrowseSession()
    try {
      const wideLoad = client.loadDirectory(wideDir)
      await wideSaturated.promise

      // Primary browse succeeds via the reserved primary slot while its automatic
      // speculative page-1 prefetch yields immediately while the 3 speculative slots are busy.
      await session.browsePage(browseDir, 0)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      expect(browseFetched).toEqual([0])

      // Primary browse still succeeds immediately via the reserved primary slot.
      const page1 = await session.browsePage(browseDir, 1)
      expect(page1.pageIndex).toBe(1)
      expect(browseFetched).toEqual([0, 1])

      releaseWide.resolve()
      await wideLoad
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('browse cursor handoff, protocol invariants, and failure lifecycle', () => {
  it('hands off cached browse prefix to loadDirectory without re-fetching and preserves store rollback isolation', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x35)
    const dirB = signedCatalogIdentity(0x36)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x45), 5, {
      entrySeedBase: 0x10,
      omittedCount: 4n,
    })
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x46), 1, {
      entrySeedBase: 0x90,
      omittedCount: 1n,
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

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirA, 0)
      await expect.poll(() => peekCachedPageViaSession(client, dirA, 1)?.pageIndex).toBe(1)
      expect(fetchedA).toEqual([0, 1])

      // loadDirectory reuses cached pages 0..1 and fetches only pages 2..4.
      const committedA = await client.loadDirectory(dirA)
      expect(committedA.pageCount).toBe(5)
      expect(committedA.omittedCount).toBe(4n)
      expect(fetchedA).toEqual([0, 1, 2, 3, 4])

      // Once committed, browsePage serves directly from the store with exact omittedCount.
      const page0FromStore = await session.browsePage(dirA, 0)
      expect(page0FromStore.omittedCount).toBe(4n)
      expect(fetchedA).toEqual([0, 1, 2, 3, 4])
    } finally {
      session.cancel()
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
    const tightSession = tightClient.createBrowseSession()
    try {
      const browsedA0 = await tightSession.browsePage(dirA, 0)
      expect(browsedA0.pageIndex).toBe(0)

      await expect(tightClient.loadDirectory(dirA)).rejects.toSatisfy(
        (error: unknown) => error instanceof CatalogPageStoreError && error.kind === 'resource-limit' && !error.storeExhausted,
      )
      // Healthy sibling still commits because oversized dirA rolled back cleanly.
      const committedB = await tightClient.loadDirectory(dirB)
      expect(committedB.entryCount).toBe(1)
    } finally {
      tightSession.cancel()
      tightClient.close()
      fixture.close()
    }
  })

  it('evicts old pages under bounded limits, preserves parked cursor across rewinds, and isolates cursor from failed fetches', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x37)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x47), 4)
    const fetched: number[] = []
    let failPage2Once = true
    // Budget holds at most 1 page (~1.7 KiB per 1-entry page) so each advance evicts the prior page.
    const coordinator = createBrowseCoordinatorHarness({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          if (request.pageIndex === 2 && failPage2Once) {
            failPage2Once = false
            throw new Error('transient page 2 hiccup')
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      await coordinator.browsePage(dirId, 0)
      await coordinator.browsePage(dirId, 1)
      expect(fetched).toEqual([0, 1])

      // Page 0 was evicted by page 1, so browsing page 0 re-fetches page 0 only...
      const rewound0 = await coordinator.browsePage(dirId, 0)
      expect(rewound0.pageIndex).toBe(0)
      expect(fetched).toEqual([0, 1, 0])

      // A transient failure on page 2 leaves the parked cursor at nextPageIndex=2 intact.
      await expect(coordinator.browsePage(dirId, 2)).rejects.toThrow('transient page 2 hiccup')
      const page2 = await coordinator.browsePage(dirId, 2)
      expect(page2.pageIndex).toBe(2)
      expect(fetched).toEqual([0, 1, 0, 2, 2])
    } finally {
      coordinator.close()
      fixture.close()
    }
  })

  it('reports cross-page omittedCount mismatches and intra-page name collisions as protocol violations', async () => {
    const fixture = createSignedCatalogFixture()
    const dirOmitted = signedCatalogIdentity(0x38)
    const genOmitted = signedCatalogIdentity(0x48)
    const page0 = await fixture.sealPage({
      directoryId: dirOmitted,
      generation: genOmitted,
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: new Uint8Array(32),
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x91), name: 'alpha.txt' }],
    })
    const page1 = await fixture.sealPage({
      directoryId: dirOmitted,
      generation: genOmitted,
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: page0.commitment,
      omittedCount: 2n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x92), name: 'beta.txt' }],
    })

    const dirCollision = signedCatalogIdentity(0x3f)
    const collisionPage = await fixture.sealPage({
      directoryId: dirCollision,
      generation: signedCatalogIdentity(0x4f),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0x93), name: 'README.txt' },
        { kind: 'file', id: signedCatalogIdentity(0x94), name: 'readme.txt' },
      ],
    })

    const protocolFailureRecorded = deferred<void>()
    const omittedFailures: unknown[] = []
    const omittedClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => (request.pageIndex === 0 ? page0.object : page1.object),
        failProtocol: async (reason) => {
          omittedFailures.push(reason)
          protocolFailureRecorded.resolve()
        },
      },
    })

    const collisionFailures: unknown[] = []
    const collisionClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async () => collisionPage.object,
        failProtocol: async (reason) => {
          collisionFailures.push(reason)
        },
      },
    })

    const omittedSession = omittedClient.createBrowseSession()
    const collisionSession = collisionClient.createBrowseSession()
    try {
      await omittedSession.browsePage(dirOmitted, 0)
      // Background session prefetch swallows the rejection for the UI, but failProtocol must still fire.
      await protocolFailureRecorded.promise
      expect(omittedFailures).toHaveLength(1)
      expect(omittedFailures[0]).toBeInstanceOf(CatalogProtocolError)

      await expect(collisionSession.browsePage(dirCollision, 0)).rejects.toBeInstanceOf(CatalogClientError)
      expect(collisionFailures).toHaveLength(1)
      expect(collisionFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      omittedSession.cancel()
      collisionSession.cancel()
      omittedClient.close()
      collisionClient.close()
      fixture.close()
    }
  })

  it('persists retryable browse failures and clears them via clearFailure without abusing store.abort()', async () => {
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
    const inner = new MemoryCatalogPageStore()
    let aborts = 0
    let clears = 0
    const store: CatalogPageStore = {
      loadDirectory: (id) => inner.loadDirectory(id),
      loadFailure: (id) => inner.loadFailure(id),
      loadPage: (dir, idx) => inner.loadPage(dir, idx),
      nodeOwner: (id) => inner.nodeOwner(id),
      begin: (id) => {
        const staging = inner.begin(id)
        return {
          stage: (page) => staging.stage(page),
          commit: (dir) => staging.commit(dir),
          abort: () => {
            aborts += 1
            staging.abort()
          },
        }
      },
      storeFailure: (cached) => inner.storeFailure(cached),
      clearFailure: (id) => {
        clears += 1
        inner.clearFailure(id)
      },
      close: () => inner.close(),
    }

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

    const session = client.createBrowseSession()
    try {
      await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      // Cached failure blocks non-explicit retry and premature explicit retry.
      await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(session.browsePage(dirId, 0, { explicitRetry: true })).rejects.toBeInstanceOf(DirectoryFailureError)

      nowMs = 2_000
      shouldFail = false
      const retried = await session.browsePage(dirId, 0, { explicitRetry: true })
      expect(retried.pageIndex).toBe(0)
      expect(clears).toBe(1)
      expect(aborts).toBe(0)

      // The superseded failure was cleared, so a subsequent non-retry loadDirectory succeeds!
      const committed = await client.loadDirectory(dirId)
      expect(committed.pageCount).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps the backing store open until a late or detached browse fetch settles on client close', async () => {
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

    const session = client.createBrowseSession()
    const waiterAbort = new AbortController()
    const pending = session.browsePage(dirId, 0, { signal: waiterAbort.signal })
    await fetchStarted.promise
    // Detach the sole waiter BEFORE client.close() so the settling promise is only in #pendingCleanup.
    waiterAbort.abort(new DOMException('Navigated away', 'AbortError'))
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' })

    session.cancel()
    client.close()
    expect(storeClosed).toBe(false)

    lateFetch.resolve(pages[0]!.object)
    await storeClosedGate.promise
    expect(storeClosed).toBe(true)
    fixture.close()
  })
})

describe('browse directory invalidation boundary', () => {
  it('prevents an in-flight prefetch from resurrecting browse cache or stealing a cursor slot after loadDirectory commits', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x51)
    const dirB = signedCatalogIdentity(0x52)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x61), 3, { entrySeedBase: 0x10 })
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x62), 2, { entrySeedBase: 0x40 })
    const prefetchStarted = deferred<void>()
    const releasePrefetch = deferred<void>()
    let page1RequestsA = 0
    const fetchedB: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Single page (~1.7 KiB) and cursor slots prove a resurrected dirA entry would evict dirB's page or cursor.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 1 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) {
            fetchedB.push(request.pageIndex)
            return pagesB[request.pageIndex]!.object
          }
          if (request.pageIndex === 1) {
            page1RequestsA += 1
            if (page1RequestsA === 1) {
              prefetchStarted.resolve()
              await releasePrefetch.promise
            }
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirA, 0)
      await prefetchStarted.promise

      // loadDirectory joins the active page-1 prefetch and commits dirA cleanly with zero duplicate RPCs.
      const loadA = client.loadDirectory(dirA)
      releasePrefetch.resolve()
      const committedA = await loadA
      expect(committedA.pageCount).toBe(3)
      expect(page1RequestsA).toBe(1)
      expect(cachedPageIndicesViaSession(client, dirA, 3)).toEqual([0, 1, 2])

      // Park dirB's page and cursor in the sole browse LRU slots and drain any late prefetch continuations.
      expect((await client.findEntry(dirB, 'file-0000.bin'))?.page.pageIndex).toBe(0)
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      // Committed dirA pages stay synchronously peekable without resurrecting into browse LRU or evicting dirB.
      expect(peekCachedPageViaSession(client, dirA, 1)?.pageIndex).toBe(1)
      expect(cachedPageIndicesViaSession(client, dirA, 3)).toEqual([0, 1, 2])
      expect(peekCachedPageViaSession(client, dirB, 0)?.pageIndex).toBe(0)

      // Advancing dirB to page 1 must reuse its parked cursor without rewinding to page 0.
      const pageB1 = await session.browsePage(dirB, 1)
      expect(pageB1.pageIndex).toBe(1)
      expect(fetchedB).toEqual([0, 1])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps an adopted primary browse alive across loadDirectory commit without resurrecting dirA or disturbing dirB', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x53)
    const dirB = signedCatalogIdentity(0x54)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x63), 3, { entrySeedBase: 0x20 })
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x64), 3, { entrySeedBase: 0x50 })
    const prefetchA1Started = deferred<void>()
    const releasePrefetchA1 = deferred<void>()
    const browseB0Started = deferred<void>()
    const releaseBrowseB0 = deferred<void>()
    let page1RequestsA = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) {
            if (request.pageIndex === 0) {
              browseB0Started.resolve()
              await releaseBrowseB0.promise
            }
            return pagesB[request.pageIndex]!.object
          }
          if (request.pageIndex === 1) {
            page1RequestsA += 1
            if (page1RequestsA === 1) {
              prefetchA1Started.resolve()
              await releasePrefetchA1.promise
            }
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      await session.browsePage(dirA, 0)
      await prefetchA1Started.promise

      // Primary browse adopts the in-flight prefetch while loadDirectory joins the same flight
      // and an unrelated dirB browse is also in flight.
      const primaryA1 = session.browsePage(dirA, 1)
      const primaryB0 = sessionB.browsePage(dirB, 0)
      await browseB0Started.promise

      const loadA = client.loadDirectory(dirA)

      releasePrefetchA1.resolve()
      releaseBrowseB0.resolve()
      const [committedA, pageA1, pageB0] = await Promise.all([loadA, primaryA1, primaryB0])

      expect(committedA.pageCount).toBe(3)
      expect(page1RequestsA).toBe(1)
      expect(pageA1.pageIndex).toBe(1)
      expect(pageB0.pageIndex).toBe(0)
      expect(peekCachedPageViaSession(client, dirA, 0)?.pageIndex).toBe(0)
      expect(cachedPageIndicesViaSession(client, dirA, 3)).toEqual([0, 1, 2])
      expect(peekCachedPageViaSession(client, dirB, 0)?.pageIndex).toBe(0)
    } finally {
      sessionB.cancel()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('prevents a stale prefetch from bypassing a persisted DirectoryFailureError and allows subsequent explicit retries to cache', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x55)
    const otherDir = signedCatalogIdentity(0x58)
    const gen1 = signedCatalogIdentity(0x65)
    const gen1Text = encodeBase64Url(gen1)
    const pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x30 })
    const otherPages = await buildPages(fixture, otherDir, signedCatalogIdentity(0x68), 1, { entrySeedBase: 0x70 })
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xab),
      500n,
    )
    let nowMs = 1_000
    let page0Phase: 'initial' | 'fail' | 'recovered' = 'initial'
    const prefetchStarted = deferred<void>()
    const releasePrefetch = deferred<void>()
    const releaseRecoveredPage1 = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Single page slot lets browsing otherDir evict dirId#0 without cancelling session's dirId#1 prefetch.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      now: () => nowMs,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === otherDir[0]) return otherPages[0]!.object
          if (request.pageIndex === 0) {
            if (page0Phase === 'fail') return failureObject
            return pages[0]!.object
          }
          if (request.pageIndex === 1 && page0Phase !== 'recovered') {
            prefetchStarted.resolve()
            await releasePrefetch.promise
            return pages[1]!.object
          }
          if (request.pageIndex === 1 && page0Phase === 'recovered') {
            await releaseRecoveredPage1.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    const otherSession = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await prefetchStarted.promise

      // Evict dirId#0 so loadDirectory fetches page 0 remotely and observes an authenticated failure.
      await otherSession.browsePage(otherDir, 0)
      page0Phase = 'fail'
      await expect(client.loadDirectory(dirId)).rejects.toBeInstanceOf(DirectoryFailureError)

      releasePrefetch.resolve()
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      expect(cachedPageIndicesViaSession(client, dirId, 3)).toEqual([])
      await expect(otherSession.browsePage(dirId, 1)).rejects.toBeInstanceOf(DirectoryFailureError)

      // After backoff, a fresh explicit retry started after invalidation must cache normally.
      nowMs = 2_000
      page0Phase = 'recovered'
      const retried0 = await session.browsePage(dirId, 0, { explicitRetry: true })
      expect(retried0.generationText).toBe(gen1Text)
      expect(peekCachedPageViaSession(client, dirId, 0)?.generationText).toBe(gen1Text)
    } finally {
      releaseRecoveredPage1.resolve()
      otherSession.cancel()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('serves remaining browse steps from committed storage without refetching once loadDirectory commits mid-walk', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x56)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x67), 3)
    const browsePage0Started = deferred<void>()
    const releaseBrowsePage0 = deferred<void>()
    const fetchedIndices: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetchedIndices.push(request.pageIndex)
          if (request.pageIndex === 0) {
            browsePage0Started.resolve()
            await releaseBrowsePage0.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      const browsePage2 = session.browsePage(dirId, 2)
      await browsePage0Started.promise

      // loadDirectory joins the active page-0 flight and pipelines pages 1..2 to commit without duplicate RPCs.
      const loadTask = client.loadDirectory(dirId)
      releaseBrowsePage0.resolve()

      const [committed, page2] = await Promise.all([loadTask, browsePage2])
      expect(committed.pageCount).toBe(3)
      expect(page2.pageIndex).toBe(2)
      expect(fetchedIndices).toEqual([0, 1, 2])
      expect(cachedPageIndicesViaSession(client, dirId, 3)).toEqual([0, 1, 2])
      expect(peekCachedPageViaSession(client, dirId, 2)?.pageIndex).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('global page-level LRU eviction and rewind cursor stability', () => {
  it('evicts pages by global page-level LRU across directories so entering a subfolder preserves hot parent pages for 0-RTT selection', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const homeId = signedCatalogIdentity(0x71)
    const subId = signedCatalogIdentity(0x72)
    const fileAId = signedCatalogIdentity(0x73)
    const fileBId = signedCatalogIdentity(0x74)
    const rootPage = await fixture.sealPage({
      directoryId: rootId,
      generation: signedCatalogIdentity(0x81),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'directory', id: homeId, name: 'Home' }],
    })
    const homePages: SealedCatalogPage[] = []
    let prevHome: Uint8Array<ArrayBuffer> = new Uint8Array(32)
    const homeGen = signedCatalogIdentity(0x82)
    for (let pageIndex = 0; pageIndex < 6; pageIndex += 1) {
      const entries = pageIndex === 5
        ? [{ kind: 'directory' as const, id: subId, name: 'sub-folder' }]
        : [{ kind: 'file' as const, id: signedCatalogIdentity(0x90 + pageIndex), name: `f-${pageIndex}.bin`, expectedSize: 10n }]
      const sealed = await fixture.sealPage({
        directoryId: homeId,
        generation: homeGen,
        pageIndex,
        pageCount: 6,
        previousCommitment: prevHome,
        entries,
      })
      homePages.push(sealed)
      prevHome = sealed.commitment
    }
    const subPage = await fixture.sealPage({
      directoryId: subId,
      generation: signedCatalogIdentity(0x83),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: fileAId, name: 'a.txt', expectedSize: 100n },
        { kind: 'file', id: fileBId, name: 'b.txt', expectedSize: 200n },
      ],
    })

    const fetched: string[] = []
    const rootIdText = encodeBase64Url(rootId)
    const homeIdText = encodeBase64Url(homeId)
    const subIdText = encodeBase64Url(subId)
    // Budget holds ~4 single-entry pages (~1.7 KiB each), forcing eviction while keeping a sliding window.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 7 * 1024, maxCursors: 4 },
      operations: {
        fetchPage: async (request) => {
          const dirText = encodeBase64Url(request.directoryId)
          fetched.push(`${dirText}#${request.pageIndex}`)
          if (dirText === rootIdText) return rootPage.object
          if (dirText === homeIdText) return homePages[request.pageIndex]!.object
          return subPage.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(rootId, 0)
      for (let pageIndex = 0; pageIndex < 6; pageIndex += 1) {
        await session.browsePage(homeId, pageIndex)
      }
      // Entering SubFolder on page 5 must only evict Home's coldest page (page 2), keeping page 5 hot.
      const subLoaded = await session.browsePage(subId, 0)
      expect(peekCachedPageViaSession(client, homeId, 5)?.pageIndex).toBe(5)
      expect(cachedPageIndicesViaSession(client, homeId, 6).length).toBeGreaterThanOrEqual(2)

      fetched.length = 0
      const policy = new SelectionPolicy(false)
      const subAncestry = [rootIdText, homeIdText, subIdText]
      policy.set(subLoaded.entries[0]!, subAncestry, true)
      const firstShape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(firstShape.kind).toBe('single-file')
      // Home and SubFolder never re-fetch; non-polluting scan reads evicted root without disturbing browse LRU.
      expect(fetched).toEqual([`${rootIdText}#0`])
      expect(peekCachedPageViaSession(client, homeId, 5)?.pageIndex).toBe(5)
      expect(peekCachedPageViaSession(client, subId, 0)?.pageIndex).toBe(0)

      // Subsequent checkbox toggles in SubFolder keep Home and SubFolder at 0 RTT with zero LRU thrashing.
      fetched.length = 0
      policy.set(subLoaded.entries[1]!, subAncestry, true)
      const secondShape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(secondShape).toEqual({
        kind: 'tree',
        suggestedName: 'sub-folder',
        rootPath: ['Home', 'sub-folder'],
        knownFileCount: 2,
        knownDirectoryCount: 0,
        knownPathBytes: 32,
        knownBytes: 300n,
        complete: true,
      })
      expect(fetched).toEqual([`${rootIdText}#0`])
      expect(peekCachedPageViaSession(client, rootId, 0)).toBeUndefined()
      expect(peekCachedPageViaSession(client, homeId, 5)?.pageIndex).toBe(5)
      expect(peekCachedPageViaSession(client, subId, 0)?.pageIndex).toBe(0)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('parks the active rewind cursor once eviction breaks prefix 0..k so sequential walks stay O(N) instead of O(N^2)', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x75)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x85), 6)
    const fetched: number[] = []
    // Budget holds 2 pages (~1.7 KiB each): walking 0 -> 1 -> 2 evicts page 0.
    const coordinator = createBrowseCoordinatorHarness({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 3_800, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      // Advance to page 4 to park the forward cursor at nextPageIndex=5.
      for (let pageIndex = 0; pageIndex <= 4; pageIndex += 1) {
        await coordinator.browsePage(dirId, pageIndex)
      }
      fetched.length = 0

      // Sequentially rewind 0 -> 1 -> 2 -> 3: page 2 evicts page 0, updating the cursor to 3
      // so advancing to page 3 takes 1 RPC rather than replaying 0..3 from scratch.
      await coordinator.browsePage(dirId, 0)
      await coordinator.browsePage(dirId, 1)
      await coordinator.browsePage(dirId, 2)
      await coordinator.browsePage(dirId, 3)
      expect(fetched).toEqual([0, 1, 2, 3])
    } finally {
      coordinator.close()
      fixture.close()
    }
  })
})
