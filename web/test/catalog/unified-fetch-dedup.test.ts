import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import { CatalogClient, CatalogClientError, DirectoryFailureError } from '../../src/catalog/client'
import { CatalogPageFetcher, identityText } from '../../src/catalog/page-fetcher'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import { DirectoryPageChainValidator } from '../../src/catalog/page-validator'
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

async function buildPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  seedBase = 0x10,
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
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
      omittedCount: 0n,
      entries: [{
        kind: 'file',
        id: entryId,
        name: `item-${String(pageIndex).padStart(3, '0')}.bin`,
        expectedSize: BigInt((pageIndex + 1) * 100),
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

describe('unified catalog page fetch, cache reuse, and cross-mode deduplication', () => {
  it('reuses non-contiguous cached browse pages during loadDirectory after deep pagination evicts page 0', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x91)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0xa1), 5, 0x10)
    const fetched: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Holds 3 single-entry pages (~1.7 KiB each), so paging 0..4 evicts 0..1 and retains 2..4.
      browseCacheLimits: { maxBytes: 5_500, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      for (let pageIndex = 0; pageIndex < 5; pageIndex += 1) {
        await session.browsePage(dirId, pageIndex)
      }
      expect(cachedPageIndicesViaSession(client, dirId, 5)).toEqual([2, 3, 4])

      fetched.length = 0
      const committed = await client.loadDirectory(dirId)
      expect(committed.pageCount).toBe(5)
      expect(committed.entryCount).toBe(5)
      // Only missing pages 0 and 1 were fetched; non-contiguous cached pages 2..4 took 0 extra RPCs.
      expect(fetched).toEqual([0, 1])
      expect(cachedPageIndicesViaSession(client, dirId, 5)).toEqual([0, 1, 2, 3, 4])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('deduplicates in-flight BrowseSession prefetch across loadDirectory and scanDirectoryUnordered and survives session cancel', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x92)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0xa2), 3, 0x20)
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    const page2Started = deferred<void>()
    const releasePage2 = deferred<void>()
    const fetched: number[] = []
    const aborted: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request, signal) => {
          fetched.push(request.pageIndex)
          signal.addEventListener('abort', () => aborted.push(request.pageIndex), { once: true })
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
          } else if (request.pageIndex === 2) {
            page2Started.resolve()
            await releasePage2.promise
          }
          signal.throwIfAborted()
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await page1Started.promise

      const scannedIndices: number[] = []
      const loadTask = client.loadDirectory(dirId)
      await page2Started.promise
      const scanTask = client.scanDirectoryUnordered(dirId, (page) => {
        scannedIndices.push(page.pageIndex)
        return 'continue'
      })
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      // Cancelling the session detaches the speculative prefetch waiter without aborting the shared flight.
      session.cancel()
      expect(aborted).toEqual([])

      releasePage1.resolve()
      releasePage2.resolve()
      const [committed] = await Promise.all([loadTask, scanTask])

      expect(committed.pageCount).toBe(3)
      expect(scannedIndices).toEqual([0, 1, 2])
      // Strictly one wire fetch per page across browse, prefetch, loadDirectory, and scanDirectoryUnordered.
      expect(fetched).toEqual([0, 1, 2])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('never deadlocks at maximumConcurrentLoads=1 when loadDirectory overlaps with browsePage', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x93)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0xa3), 3, 0x30)
    const page0Started = deferred<void>()
    const releasePage0 = deferred<void>()
    const fetched: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          if (request.pageIndex === 0) {
            page0Started.resolve()
            await releasePage0.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session0 = client.createBrowseSession()
    const session1 = client.createBrowseSession()
    try {
      const loadTask = client.loadDirectory(dirId)
      await page0Started.promise

      // browsePage(0) joins the wire-active page-0 flight immediately without queuing;
      // browsePage(1) queues cleanly behind loadDirectory and resolves from committed storage.
      const browse0 = session0.browsePage(dirId, 0)
      const browse1 = session1.browsePage(dirId, 1)

      releasePage0.resolve()
      const [committed, page0, page1] = await Promise.all([loadTask, browse0, browse1])

      expect(committed.pageCount).toBe(3)
      expect(page0.pageIndex).toBe(0)
      expect(page1.pageIndex).toBe(1)
      expect(fetched).toEqual([0, 1, 2])
    } finally {
      session0.cancel()
      session1.cancel()
      client.close()
      fixture.close()
    }
  })

  it('preserves explicitRetry across mid-flight invalidation convergence in browsePage', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x94)
    const holdDir = signedCatalogIdentity(0x95)
    const fairDir1 = signedCatalogIdentity(0x96)
    const fairDir2 = signedCatalogIdentity(0x97)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0xa4), 1, 0x40)
    const holdPages = await buildPages(fixture, holdDir, signedCatalogIdentity(0xa5), 1, 0x50)
    const fairPages1 = await buildPages(fixture, fairDir1, signedCatalogIdentity(0xa6), 1, 0x60)
    const fairPages2 = await buildPages(fixture, fairDir2, signedCatalogIdentity(0xa7), 1, 0x70)
    const failure1 = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb1),
      500n,
    )
    const failure2 = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb2),
      500n,
    )
    const holdStarted = deferred<void>()
    const releaseHold = deferred<void>()
    const fair2Started = deferred<void>()
    const releaseFair2 = deferred<void>()
    let nowMs = 1_000
    let dirAttempt = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      now: () => nowMs,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === holdDir[0]) {
            holdStarted.resolve()
            await releaseHold.promise
            return holdPages[0]!.object
          }
          if (request.directoryId[0] === fairDir1[0]) return fairPages1[0]!.object
          if (request.directoryId[0] === fairDir2[0]) {
            fair2Started.resolve()
            await releaseFair2.promise
            return fairPages2[0]!.object
          }
          dirAttempt += 1
          if (dirAttempt === 1) return failure1
          if (dirAttempt === 2) return failure2
          return pages[request.pageIndex]!.object
        },
      },
    })

    const fairSession1 = client.createBrowseSession()
    const fairSession2 = client.createBrowseSession()
    const retrySession = client.createBrowseSession()
    try {
      // Seed initial retryable failure (500ms backoff) and advance past its retry deadline.
      await expect(retrySession.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      nowMs = 2_000

      // Hold the sole slot; queue fairDir1 (interactive #0), fairDir2 (interactive #1),
      // queuedRetryBrowse (interactive #2), and queuedRetryLoad (load #0).
      // Fairness runs hold -> fairDir1 -> queuedRetryLoad (records failure2 & bumps epoch) -> fairDir2.
      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise
      const fair1 = fairSession1.browsePage(fairDir1, 0)
      const fair2 = fairSession2.browsePage(fairDir2, 0)
      const queuedRetryBrowse = retrySession.browsePage(dirId, 0, { explicitRetry: true })
      const queuedRetryLoad = client.loadDirectory(dirId, { explicitRetry: true })

      releaseHold.resolve()
      await holdLoad
      await fair1
      await expect(queuedRetryLoad).rejects.toBeInstanceOf(DirectoryFailureError)
      await fair2Started.promise

      // Advance past failure2's 500ms backoff before releasing fair2 so queuedRetryBrowse
      // wakes with a stale epoch and loops through #recheckBeforeStep while failure2 is eligible.
      nowMs = 3_000
      releaseFair2.resolve()
      await fair2

      const page0 = await queuedRetryBrowse
      expect(page0.pageIndex).toBe(0)
      expect(dirAttempt).toBe(3)
    } finally {
      fairSession1.cancel()
      fairSession2.cancel()
      retrySession.cancel()
      client.close()
      fixture.close()
    }
  })

  it('does not leak a wire-flight waiter when beforeDispatch throws while joining an active page-0 flight', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x9a)
    const dirB = signedCatalogIdentity(0x9b)
    const dirAText = identityText(dirA, 'directory ID')
    const dirBText = identityText(dirB, 'directory ID')
    const dirBPages = await buildPages(fixture, dirB, signedCatalogIdentity(0xab), 1, 0x90)
    const dirAStarted = deferred<void>()
    let dirAAborted = false

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request, signal) => {
          if (request.directoryId[0] === dirA[0]) {
            dirAStarted.resolve()
            return await new Promise<Uint8Array<ArrayBuffer>>((_, reject) => {
              signal.addEventListener('abort', () => {
                dirAAborted = true
                reject(signal.reason ?? new DOMException('aborted', 'AbortError'))
              }, { once: true })
            })
          }
          return dirBPages[request.pageIndex]!.object
        },
      },
    })

    const firstAbort = new AbortController()
    try {
      const first = fetcher.fetchPrimaryFirstPage(dirA, dirAText, { signal: firstAbort.signal })
      await dirAStarted.promise

      // Second waiter joins the active page-0 flight without an abort signal and fails in beforeDispatch.
      await expect(
        fetcher.fetchPrimaryFirstPage(dirA, dirAText, {
          signal: undefined,
          beforeDispatch: () => {
            throw new Error('beforeDispatch rejected')
          },
        }),
      ).rejects.toThrow('beforeDispatch rejected')
      expect(dirAAborted).toBe(false)

      // Cancelling the sole real waiter must abort the underlying RPC synchronously and release the slot.
      const firstRejection = expect(first).rejects.toMatchObject({ name: 'AbortError' })
      firstAbort.abort(new DOMException('first waiter left', 'AbortError'))
      expect(dirAAborted).toBe(true)
      await firstRejection

      const dirBFirst = await fetcher.fetchPrimaryFirstPage(dirB, dirBText, { signal: undefined })
      expect(dirBFirst.kind).toBe('page')
    } finally {
      fetcher.close(new DOMException('test cleanup', 'AbortError'))
      fixture.close()
    }
  })

  it('defers beforeDispatch until wire-slot admission and invokes it once on a queued page-0 fetch', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x9c)
    const dirB = signedCatalogIdentity(0x9d)
    const dirAText = identityText(dirA, 'directory ID')
    const dirBText = identityText(dirB, 'directory ID')
    const dirAPages = await buildPages(fixture, dirA, signedCatalogIdentity(0xac), 1, 0xa0)
    const dirBPages = await buildPages(fixture, dirB, signedCatalogIdentity(0xad), 1, 0xb0)
    const dirAStarted = deferred<void>()
    const releaseDirA = deferred<void>()
    let beforeDispatchCalls = 0

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            dirAStarted.resolve()
            await releaseDirA.promise
            return dirAPages[0]!.object
          }
          return dirBPages[0]!.object
        },
      },
    })

    try {
      const firstA = fetcher.fetchPrimaryFirstPage(dirA, dirAText, { signal: undefined })
      await dirAStarted.promise

      const firstB = fetcher.fetchPrimaryFirstPage(dirB, dirBText, {
        signal: undefined,
        beforeDispatch: () => {
          beforeDispatchCalls += 1
        },
      })
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      expect(beforeDispatchCalls).toBe(0)

      releaseDirA.resolve()
      const [resultA, resultB] = await Promise.all([firstA, firstB])
      expect(resultA.kind).toBe('page')
      expect(resultB.kind).toBe('page')
      expect(beforeDispatchCalls).toBe(1)
    } finally {
      fetcher.close(new DOMException('test cleanup', 'AbortError'))
      fixture.close()
    }
  })
})

describe('atomic browse publish and wire-slot release boundaries', () => {
  it('publishes interactive pages before wire-slot release so dual queued waiters under 4-slot saturation trigger strictly 1 RPC', async () => {
    const fixture = createSignedCatalogFixture()
    const holdDirs = [0x41, 0x42, 0x43, 0x44].map(seed => signedCatalogIdentity(seed))
    const targetDir = signedCatalogIdentity(0x45)
    const holdPages = await Promise.all(
      holdDirs.map((dir, index) => buildPages(fixture, dir, signedCatalogIdentity(0x51 + index), 1, 0x10 + index)),
    )
    const targetPages = await buildPages(fixture, targetDir, signedCatalogIdentity(0x59), 2, 0x60)

    const holdStarted = holdDirs.map(() => deferred<void>())
    const releaseHold = holdDirs.map(() => deferred<void>())
    const targetRequests: number[] = []
    let releaseTargetPage0: ReturnType<typeof deferred<void>> | undefined
    const targetPage0Started = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          const holdIndex = holdDirs.findIndex(dir => dir[0] === request.directoryId[0])
          if (holdIndex >= 0) {
            holdStarted[holdIndex]!.resolve()
            await releaseHold[holdIndex]!.promise
            return holdPages[holdIndex]![0]!.object
          }
          targetRequests.push(request.pageIndex)
          if (request.pageIndex === 0 && releaseTargetPage0 !== undefined) {
            targetPage0Started.resolve()
            await releaseTargetPage0.promise
          }
          return targetPages[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      // Saturate all 4 wire slots so both interactive callers enqueue behind them.
      const holds = holdDirs.map(dir => client.loadDirectory(dir))
      await Promise.all(holdStarted.map(gate => gate.promise))

      releaseTargetPage0 = deferred<void>()
      const queuedA = sessionA.browsePage(targetDir, 0)
      const queuedB = sessionB.browsePage(targetDir, 0)

      // Free only slot 0 so waiter A launches targetDir#0 while waiter B stays queued on slots 1..3.
      releaseHold[0]!.resolve()
      await holds[0]
      await targetPage0Started.promise

      // Settling waiter A must publish targetDir#0 before slot 0 wakes waiter B.
      releaseTargetPage0.resolve()
      const [pageA, pageB] = await Promise.all([queuedA, queuedB])
      expect(pageA.pageIndex).toBe(0)
      expect(pageB.pageIndex).toBe(0)
      expect(targetRequests.filter(index => index === 0)).toEqual([0])

      for (let index = 1; index < releaseHold.length; index += 1) {
        releaseHold[index]!.resolve()
      }
      await Promise.all(holds.slice(1))
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('detaches a transiently failing wire flight before slot release so a queued waiter retries cleanly', async () => {
    const fixture = createSignedCatalogFixture()
    const holdDir = signedCatalogIdentity(0x4a)
    const targetDir = signedCatalogIdentity(0x4b)
    const holdPages = await buildPages(fixture, holdDir, signedCatalogIdentity(0x5a), 1, 0x70)
    const targetPages = await buildPages(fixture, targetDir, signedCatalogIdentity(0x5b), 1, 0x80)
    const holdStarted = deferred<void>()
    const releaseHold = deferred<void>()
    let targetAttempts = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === holdDir[0]) {
            holdStarted.resolve()
            await releaseHold.promise
            return holdPages[0]!.object
          }
          targetAttempts += 1
          if (targetAttempts === 1) {
            throw new Error('transient wire glitch')
          }
          return targetPages[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise

      const queuedA = sessionA.browsePage(targetDir, 0)
      const queuedB = sessionB.browsePage(targetDir, 0)
      const rejectionA = expect(queuedA).rejects.toThrow('transient wire glitch')

      releaseHold.resolve()
      await holdLoad
      await rejectionA

      const pageB = await queuedB
      expect(pageB.pageIndex).toBe(0)
      expect(targetAttempts).toBe(2)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('publishes speculative prefetch before releasing its wire slot so a synchronously woken pipeline reuses browseCache', async () => {
    const fixture = createSignedCatalogFixture()
    const targetDir = signedCatalogIdentity(0x4c)
    const evictDir = signedCatalogIdentity(0x4d)
    const targetPages = await buildPages(fixture, targetDir, signedCatalogIdentity(0x5c), 3, 0x90)
    const evictPages = await buildPages(fixture, evictDir, signedCatalogIdentity(0x5d), 1, 0xa0)
    const prefetchPage2Started = deferred<void>()
    const releasePrefetchPage2 = deferred<void>()
    const reloadPage1Started = deferred<void>()
    const releaseReloadPage1 = deferred<void>()
    let targetPage1Calls = 0
    let targetPage2Calls = 0

    // Budget holds 2 single-entry pages (~3.4 KiB); maximumConcurrentLoads=3 gives speculativeLimit=2.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 3,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 4_000, maxCursors: 4 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === evictDir[0]) return evictPages[0]!.object
          if (request.pageIndex === 1) {
            targetPage1Calls += 1
            if (targetPage1Calls === 2) {
              reloadPage1Started.resolve()
              await releaseReloadPage1.promise
            }
          } else if (request.pageIndex === 2) {
            targetPage2Calls += 1
            if (targetPage2Calls === 1) {
              prefetchPage2Started.resolve()
              await releasePrefetchPage2.promise
            }
          }
          return targetPages[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      // Browse 0 -> 1 on sessionA so page 2 starts prefetching on wire slot 1.
      await sessionA.browsePage(targetDir, 0)
      await sessionA.browsePage(targetDir, 1)
      await prefetchPage2Started.promise

      // Promote page 0 and evict page 1 via sessionB without cancelling sessionA's page-2 prefetch.
      await sessionB.browsePage(targetDir, 0)
      await sessionB.browsePage(evictDir, 0)

      // loadDirectory reads cached page 0 and stalls on page 1 (wire slot 2), reaching speculativeLimit=2
      // so page 2 waits for subscribeSpeculativeWake.
      const loadTask = client.loadDirectory(targetDir)
      await reloadPage1Started.promise

      // Settling prefetch page 2 synchronously wakes BoundedPagePipeline.#pump on slot release;
      // browseCache must already contain page 2 so the pipeline does not issue a duplicate RPC.
      releasePrefetchPage2.resolve()
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      releaseReloadPage1.resolve()
      const committed = await loadTask
      expect(committed.pageCount).toBe(3)
      expect(targetPage2Calls).toBe(1)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('skips browseCache publish when an aborted browse or adopted-prefetch flight survives only for non-polluting scanDirectoryUnordered', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x4e)
    const dirB = signedCatalogIdentity(0x4f)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0x5e), 1, 0xb0)
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0x5f), 2, 0xc0)
    const a0Started = deferred<void>()
    const releaseA0 = deferred<void>()
    const b1Started = deferred<void>()
    const releaseB1 = deferred<void>()
    const fetchedA: number[] = []
    const fetchedB: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            fetchedA.push(request.pageIndex)
            a0Started.resolve()
            await releaseA0.promise
            return pagesA[0]!.object
          }
          fetchedB.push(request.pageIndex)
          if (request.pageIndex === 1) {
            b1Started.resolve()
            await releaseB1.promise
          }
          return pagesB[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // 1. Direct interactive page-0 browse aborts while non-polluting scan joins the same flight.
      const abortA0 = new AbortController()
      const browseA0 = session.browsePage(dirA, 0, { signal: abortA0.signal })
      await a0Started.promise

      const scannedA: number[] = []
      const scanA = client.scanDirectoryUnordered(dirA, (page) => {
        scannedA.push(page.pageIndex)
        return 'continue'
      })
      abortA0.abort(new DOMException('Cancelled browse A#0', 'AbortError'))
      await expect(browseA0).rejects.toMatchObject({ name: 'AbortError' })

      releaseA0.resolve()
      await scanA
      expect(scannedA).toEqual([0])
      expect(fetchedA).toEqual([0])
      expect(peekCachedPageViaSession(client, dirA, 0)).toBeUndefined()

      // 2. Adopted page-1 prefetch aborts synchronously with foreground while non-polluting scan joins.
      await session.browsePage(dirB, 0)
      await b1Started.promise
      const abortB1 = new AbortController()
      const browseB1 = session.browsePage(dirB, 1, { signal: abortB1.signal })
      const scannedB: number[] = []
      const scanB = client.scanDirectoryUnordered(dirB, (page) => {
        scannedB.push(page.pageIndex)
        return 'continue'
      })
      abortB1.abort(new DOMException('Cancelled adopted browse B#1', 'AbortError'))
      await expect(browseB1).rejects.toMatchObject({ name: 'AbortError' })

      releaseB1.resolve()
      await scanB
      expect(scannedB).toEqual([0, 1])
      expect(fetchedB).toEqual([0, 1])
      expect(peekCachedPageViaSession(client, dirB, 1)).toBeUndefined()
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('unified explicitRetry failure-cache gate semantics', () => {
  it('treats explicitRetry strictly as a failure-cache gate, reusing cached pages and active flights across all read APIs', async () => {
    const fixture = createSignedCatalogFixture()
    const cachedDir = signedCatalogIdentity(0x98)
    const inflightDir = signedCatalogIdentity(0x99)
    const cachedPages = await buildPages(fixture, cachedDir, signedCatalogIdentity(0xa8), 3, 0x10)
    const inflightPages = await buildPages(fixture, inflightDir, signedCatalogIdentity(0xa9), 2, 0x40)
    const page0Started = deferred<void>()
    const releasePage0 = deferred<void>()
    const fetchedCached: number[] = []
    const fetchedInflight: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === cachedDir[0]) {
            fetchedCached.push(request.pageIndex)
            return cachedPages[request.pageIndex]!.object
          }
          fetchedInflight.push(request.pageIndex)
          if (request.pageIndex === 0) {
            page0Started.resolve()
            await releasePage0.promise
          }
          return inflightPages[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      // 1. Seed browse cache pages 0 and 1 (page 0 browse + automatic page-1 prefetch),
      // then exercise all 4 read APIs with explicitRetry: true.
      await sessionA.browsePage(cachedDir, 0)
      await expect.poll(() => peekCachedPageViaSession(client, cachedDir, 1)?.pageIndex).toBe(1)
      expect(fetchedCached).toEqual([0, 1])

      expect((await sessionA.browsePage(cachedDir, 0, { explicitRetry: true })).pageIndex).toBe(0)
      expect((await client.findEntry(cachedDir, 'item-001.bin', { explicitRetry: true }))?.page.pageIndex).toBe(1)

      const scanned: number[] = []
      await client.scanDirectoryUnordered(
        cachedDir,
        (page) => {
          scanned.push(page.pageIndex)
          return page.pageIndex === 1 ? 'stop' : 'continue'
        },
        { explicitRetry: true },
      )
      expect(scanned).toEqual([0, 1])
      expect(fetchedCached).toEqual([0, 1])

      // loadDirectory with explicitRetry: true still reuses cached uncommitted pages 0 and 1, fetching only page 2.
      const committed = await client.loadDirectory(cachedDir, { explicitRetry: true })
      expect(committed.pageCount).toBe(3)
      expect(fetchedCached).toEqual([0, 1, 2])

      // 2. Active page-0 wire flight is shared across browsePage, scanDirectoryUnordered, findEntry, and loadDirectory
      // even when every joining caller passes explicitRetry: true.
      const initialBrowse0 = sessionA.browsePage(inflightDir, 0)
      await page0Started.promise

      const retryBrowse0 = sessionB.browsePage(inflightDir, 0, { explicitRetry: true })
      const retryFind = client.findEntry(inflightDir, 'item-000.bin', { explicitRetry: true })
      const scannedInflight: number[] = []
      const retryScan = client.scanDirectoryUnordered(
        inflightDir,
        (page) => {
          scannedInflight.push(page.pageIndex)
          return 'stop'
        },
        { explicitRetry: true },
      )
      const retryLoad = client.loadDirectory(inflightDir, { explicitRetry: true })

      releasePage0.resolve()
      const [b0, rb0, match, , committedInflight] = await Promise.all([
        initialBrowse0,
        retryBrowse0,
        retryFind,
        retryScan,
        retryLoad,
      ])
      expect(b0.pageIndex).toBe(0)
      expect(rb0.pageIndex).toBe(0)
      expect(match?.entry.name).toBe('item-000.bin')
      expect(scannedInflight).toEqual([0])
      expect(committedInflight.pageCount).toBe(2)
      // Strictly one wire RPC for page 0 and one for page 1 across all five concurrent callers.
      expect(fetchedInflight).toEqual([0, 1])
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('tracks explicitRetry waiters on a queued loadDirectory call across join and abort before wakeup', async () => {
    const fixture = createSignedCatalogFixture()

    async function runQueuedUpgradeCase(abortExplicitBeforeWakeup: boolean): Promise<void> {
      const seed = abortExplicitBeforeWakeup ? 0x60 : 0x40
      const holdA = signedCatalogIdentity(seed + 1)
      const holdB = signedCatalogIdentity(seed + 2)
      const holdC = signedCatalogIdentity(seed + 3)
      const targetDir = signedCatalogIdentity(seed + 4)
      const holdAPages = await buildPages(fixture, holdA, signedCatalogIdentity(seed + 11), 1, seed + 1)
      const holdBPages = await buildPages(fixture, holdB, signedCatalogIdentity(seed + 12), 1, seed + 2)
      const holdCPages = await buildPages(fixture, holdC, signedCatalogIdentity(seed + 13), 1, seed + 3)
      const targetPages = await buildPages(fixture, targetDir, signedCatalogIdentity(seed + 14), 1, seed + 4)
      const targetFailure = encodeRetryableFailure(
        fixture.descriptor.shareInstance,
        targetDir,
        signedCatalogIdentity(seed + 20),
        500n,
      )
      const holdAStarted = deferred<void>()
      const releaseHoldA = deferred<void>()
      const holdBStarted = deferred<void>()
      const releaseHoldB = deferred<void>()
      const holdCStarted = deferred<void>()
      const releaseHoldC = deferred<void>()
      let nowMs = 1_000
      let failTarget = true

      const client = new CatalogClient({
        descriptor: fixture.descriptor,
        maximumConcurrentLoads: 2,
        store: new MemoryCatalogPageStore(),
        now: () => nowMs,
        operations: {
          fetchPage: async (request) => {
            if (request.directoryId[0] === holdA[0]) {
              holdAStarted.resolve()
              await releaseHoldA.promise
              return holdAPages[0]!.object
            }
            if (request.directoryId[0] === holdB[0]) {
              holdBStarted.resolve()
              await releaseHoldB.promise
              return holdBPages[0]!.object
            }
            if (request.directoryId[0] === holdC[0]) {
              holdCStarted.resolve()
              await releaseHoldC.promise
              return holdCPages[0]!.object
            }
            return failTarget ? targetFailure : targetPages[0]!.object
          },
        },
      })

      const failSession = client.createBrowseSession()
      const holdCSession = client.createBrowseSession()
      try {
        // Occupy both primary budget slots so subsequent interactive/load calls queue.
        const loadA = client.loadDirectory(holdA)
        const loadB = client.loadDirectory(holdB)
        await Promise.all([holdAStarted.promise, holdBStarted.promise])

        // Queue interactive seedFail (#0), interactive holdC (#1), and non-retry loadDirectory(targetDir).
        const seedFail = failSession.browsePage(targetDir, 0)
        const browseC = holdCSession.browsePage(holdC, 0)
        const queuedNonRetry = client.loadDirectory(targetDir)

        // Releasing holdA runs seedFail (persists failure) then holdC, keeping both slots full while
        // queuedNonRetry remains parked in WirePageSlotPool.
        releaseHoldA.resolve()
        await loadA
        await expect(seedFail).rejects.toBeInstanceOf(DirectoryFailureError)
        await holdCStarted.promise

        // Cooldown elapses; an explicitRetry waiter joins the still-queued DirectoryLoadCall.
        nowMs = 2_000
        failTarget = false
        const retryAbort = new AbortController()
        const joinedRetry = client.loadDirectory(targetDir, {
          explicitRetry: true,
          signal: retryAbort.signal,
        })

        if (abortExplicitBeforeWakeup) {
          retryAbort.abort(new DOMException('retry waiter left', 'AbortError'))
          await expect(joinedRetry).rejects.toMatchObject({ name: 'AbortError' })
        }

        const nonRetryAssertion = abortExplicitBeforeWakeup
          ? expect(queuedNonRetry).rejects.toBeInstanceOf(DirectoryFailureError)
          : undefined

        releaseHoldB.resolve()
        releaseHoldC.resolve()
        await Promise.all([loadB, browseC])

        if (nonRetryAssertion !== undefined) {
          await nonRetryAssertion
        } else {
          const [committedA, committedB] = await Promise.all([queuedNonRetry, joinedRetry])
          expect(committedA.pageCount).toBe(1)
          expect(committedB.pageCount).toBe(1)
        }
      } finally {
        failSession.cancel()
        holdCSession.cancel()
        client.close()
      }
    }

    try {
      await runQueuedUpgradeCase(false)
      await runQueuedUpgradeCase(true)
    } finally {
      fixture.close()
    }
  })
})

describe('narrowed browse fetch result contract', () => {
  it('returns unified page results without mutating caller validators across launched, joined, and post-queue cached paths', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0x81)
    const dirB = signedCatalogIdentity(0x82)
    const dirC = signedCatalogIdentity(0x83)
    const dirAText = identityText(dirA, 'directory ID')
    const dirBText = identityText(dirB, 'directory ID')
    const dirCText = identityText(dirC, 'directory ID')
    const dirAPages = await buildPages(fixture, dirA, signedCatalogIdentity(0x91), 2, 0x10)
    const dirBPages = await buildPages(fixture, dirB, signedCatalogIdentity(0x92), 1, 0x20)
    const dirCFailure = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirC,
      signedCatalogIdentity(0x93),
      250n,
    )
    const dirAStarted = deferred<void>()
    const releaseDirA = deferred<void>()
    const dirBStarted = deferred<void>()
    const releaseDirB = deferred<void>()

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            if (request.pageIndex === 0) {
              dirAStarted.resolve()
              await releaseDirA.promise
            }
            return dirAPages[request.pageIndex]!.object
          }
          if (request.directoryId[0] === dirB[0]) {
            dirBStarted.resolve()
            await releaseDirB.promise
            return dirBPages[0]!.object
          }
          return dirCFailure
        },
      },
    })

    const newValidator = () =>
      new DirectoryPageChainValidator({
        syntheticRootId: fixture.descriptor.syntheticRootId,
        checkPageUniqueness: true,
      })

    try {
      // 1. Joined path: fetchInteractivePage piggybacks on a non-browse primary flight,
      //    validates/publishes internally, and leaves the input validator unmutated.
      const primaryA0 = fetcher.fetchPrimaryFirstPage(dirA, dirAText, { signal: undefined })
      await dirAStarted.promise
      const joinedInput = newValidator()
      const joinedInteractive = fetcher.fetchInteractivePage(
        dirAText,
        { directoryId: dirA, pageIndex: 0 },
        {
          signal: undefined,
          explicitRetry: false,
          startEpoch: fetcher.state.directoryEpoch(dirAText),
          validator: joinedInput,
        },
      )
      releaseDirA.resolve()
      const [, joinedResult] = await Promise.all([primaryA0, joinedInteractive])
      expect(joinedResult.kind).toBe('page')
      if (joinedResult.kind !== 'page') throw new Error('expected page result')
      expect(joinedResult.page.pageIndex).toBe(0)
      expect(joinedResult.validator.nextPageIndex).toBe(1)
      expect(joinedInput.nextPageIndex).toBe(0)
      expect(fetcher.state.peekPage(dirAText, 0)?.pageIndex).toBe(0)

      // 2. Launched + post-queue cached paths: while dirB holds the single wire slot,
      //    queue a second interactive fetch for dirB#0 so it wakes on the cache hit.
      const launchedInput = newValidator()
      const launchedB = fetcher.fetchInteractivePage(
        dirBText,
        { directoryId: dirB, pageIndex: 0 },
        {
          signal: undefined,
          explicitRetry: false,
          startEpoch: fetcher.state.directoryEpoch(dirBText),
          validator: launchedInput,
        },
      )
      await dirBStarted.promise
      // Speculative fetch yields skipped while the single wire slot is busy.
      const busySpeculative = await fetcher.fetchSpeculativePage(
        dirAText,
        { directoryId: dirA, generation: joinedResult.validator.generation!, pageIndex: 1 },
        {
          signal: undefined,
          startEpoch: fetcher.state.directoryEpoch(dirAText),
          validator: joinedResult.validator,
        },
      )
      expect(busySpeculative).toEqual({ kind: 'skipped' })

      // Queue an interactive fetch for already-cached dirA#0 behind dirB so it resolves via
      // the post-queue cache path inside #dispatchWithSlot.
      const cachedInput = newValidator()
      const queuedCachedA0 = fetcher.fetchInteractivePage(
        dirAText,
        { directoryId: dirA, pageIndex: 0 },
        {
          signal: undefined,
          explicitRetry: false,
          startEpoch: fetcher.state.directoryEpoch(dirAText),
          validator: cachedInput,
        },
      )
      releaseDirB.resolve()
      const [launchedResult, cachedResult] = await Promise.all([launchedB, queuedCachedA0])
      expect(launchedResult.kind).toBe('page')
      if (launchedResult.kind !== 'page') throw new Error('expected launched page result')
      expect(launchedResult.validator.nextPageIndex).toBe(1)
      expect(launchedInput.nextPageIndex).toBe(0)

      expect(cachedResult.kind).toBe('page')
      if (cachedResult.kind !== 'page') throw new Error('expected cached page result')
      expect(cachedResult.page.pageIndex).toBe(0)
      expect(cachedResult.validator.nextPageIndex).toBe(1)
      expect(cachedInput.nextPageIndex).toBe(0)

      // 3. Failure path: page-0 DirectoryFailure returns `{ kind: 'failure', failure }`.
      const failureResult = await fetcher.fetchInteractivePage(
        dirCText,
        { directoryId: dirC, pageIndex: 0 },
        {
          signal: undefined,
          explicitRetry: false,
          startEpoch: fetcher.state.directoryEpoch(dirCText),
          validator: newValidator(),
        },
      )
      expect(failureResult.kind).toBe('failure')
      if (failureResult.kind !== 'failure') throw new Error('expected failure result')
      expect(failureResult.failure.retryable).toBe(true)

      // 4. Speculative launch path returns `{ kind: 'page', page, validator }` without mutating input.
      const speculativeInput = joinedResult.validator
      const speculativeResult = await fetcher.fetchSpeculativePage(
        dirAText,
        { directoryId: dirA, generation: speculativeInput.generation!, pageIndex: 1 },
        {
          signal: undefined,
          startEpoch: fetcher.state.directoryEpoch(dirAText),
          validator: speculativeInput,
        },
      )
      expect(speculativeResult.kind).toBe('page')
      if (speculativeResult.kind !== 'page') throw new Error('expected speculative page result')
      expect(speculativeResult.page.pageIndex).toBe(1)
      expect(speculativeResult.validator.nextPageIndex).toBe(2)
      expect(speculativeInput.nextPageIndex).toBe(1)
    } finally {
      fetcher.close(new DOMException('test cleanup', 'AbortError'))
      fixture.close()
    }
  })

  it('funnels chain protocol violations on joined interactive fetches through failProtocol', async () => {
    const fixture = createSignedCatalogFixture()
    const dir = signedCatalogIdentity(0x84)
    const dirText = identityText(dir, 'directory ID')
    const generation = signedCatalogIdentity(0x94)
    const pages = await buildPages(fixture, dir, generation, 2, 0x30)
    const brokenPage1 = await fixture.sealPage({
      directoryId: dir,
      generation,
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: new Uint8Array(32).fill(0xee),
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0xd1), name: 'file-001.bin', expectedSize: 16n },
      ],
    })
    const started = deferred<void>()
    const release = deferred<void>()
    const protocolFailures: unknown[] = []

    const fetcher = new CatalogPageFetcher({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 2,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) return pages[0]!.object
          started.resolve()
          await release.promise
          return brokenPage1.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    try {
      const firstValidator = new DirectoryPageChainValidator({
        syntheticRootId: fixture.descriptor.syntheticRootId,
        checkPageUniqueness: true,
      })
      // Fetch page 0 via non-polluting primary fetch so browseCache stays empty
      // and brokenPage1 is caught on the joined interactive validation path.
      const first = await fetcher.fetchPrimaryFirstPage(dir, dirText, {
        signal: undefined,
      })
      expect(first.kind).toBe('page')
      if (first.kind !== 'page') throw new Error('expected page 0')
      fetcher.state.acceptValidatedPage(firstValidator, first.page)

      // Launch a continuation pipeline fetch for page 1 (no publishPlan), then join it interactively.
      const pipelinePromise = fetcher.pipelineContinuationPages({
        directoryId: dir,
        directoryIdText: dirText,
        generation: generation.slice(),
        startPageIndex: 1,
        pageCount: 2,
        signal: undefined,
        onPage: () => 'continue',
      })
      await started.promise

      const joined = fetcher.fetchInteractivePage(
        dirText,
        { directoryId: dir, generation: generation.slice(), pageIndex: 1 },
        {
          signal: undefined,
          explicitRetry: false,
          startEpoch: fetcher.state.directoryEpoch(dirText),
          validator: firstValidator,
        },
      )
      release.resolve()

      await pipelinePromise
      await expect(joined).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(fetcher.state.peekPage(dirText, 0)).toBeUndefined()
    } finally {
      fetcher.close(new DOMException('test cleanup', 'AbortError'))
      fixture.close()
    }
  })
})
