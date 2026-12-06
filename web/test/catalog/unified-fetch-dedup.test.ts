import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import { CatalogClient, DirectoryFailureError } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import {
  cachedPageIndicesViaSession,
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

    try {
      for (let pageIndex = 0; pageIndex < 5; pageIndex += 1) {
        await client.browsePage(dirId, pageIndex)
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
      client.close()
      fixture.close()
    }
  })

  it('deduplicates in-flight BrowseSession prefetch across loadDirectory and scanDirectory and survives session cancel', async () => {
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
      const scanTask = client.scanDirectory(dirId, (page) => {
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
      // Strictly one wire fetch per page across browse, prefetch, loadDirectory, and scanDirectory.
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

    try {
      const loadTask = client.loadDirectory(dirId)
      await page0Started.promise

      // browsePage(0) joins the wire-active page-0 flight immediately without queuing;
      // browsePage(1) queues cleanly behind loadDirectory and resolves from committed storage.
      const browse0 = client.browsePage(dirId, 0)
      const browse1 = client.browsePage(dirId, 1)

      releasePage0.resolve()
      const [committed, page0, page1] = await Promise.all([loadTask, browse0, browse1])

      expect(committed.pageCount).toBe(3)
      expect(page0.pageIndex).toBe(0)
      expect(page1.pageIndex).toBe(1)
      expect(fetched).toEqual([0, 1, 2])
    } finally {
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
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0xa4), 2, 0x40)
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

    try {
      // Seed initial retryable failure (500ms backoff) and advance past its retry deadline.
      await expect(client.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      nowMs = 2_000

      // Hold the sole slot; queue fairDir1 (interactive #0), fairDir2 (interactive #1),
      // queuedRetryBrowse (interactive #2), and queuedRetryLoad (load #0).
      // Fairness runs hold -> fairDir1 -> queuedRetryLoad (records failure2 & bumps epoch) -> fairDir2.
      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise
      const fair1 = client.browsePage(fairDir1, 0)
      const fair2 = client.browsePage(fairDir2, 0)
      const queuedRetryBrowse = client.browsePage(dirId, 0, { explicitRetry: true })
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
      client.close()
      fixture.close()
    }
  })
})
