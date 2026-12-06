import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import { CatalogClient, DirectoryFailureError } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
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
  entrySeedBase: number,
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const entryId = new Uint8Array(16)
    entryId[0] = (entrySeedBase + pageIndex) & 0xff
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

describe('catalog primary admission queuing and fairness', () => {
  it('queues concurrent loadDirectory and browsePage calls beyond maximumConcurrentLoads without failing', async () => {
    const fixture = createSignedCatalogFixture()
    const dirs = Array.from({ length: 6 }, (_, i) => signedCatalogIdentity(0x10 + i))
    const prefetchDir = signedCatalogIdentity(0x1f)
    const pageSets = await Promise.all(
      dirs.map((dir, i) => buildPages(fixture, dir, signedCatalogIdentity(0x30 + i), 1, 0x40 + i * 4)),
    )
    const prefetchPages = await buildPages(fixture, prefetchDir, signedCatalogIdentity(0x3f), 2, 0x90)

    let active = 0
    let peak = 0
    const started: number[] = []
    const prefetchRequests: number[] = []
    const startedSignals = dirs.map(() => deferred<void>())
    const gates = dirs.map(() => deferred<void>())

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 2,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === prefetchDir[0]) {
            prefetchRequests.push(request.pageIndex)
            return prefetchPages[request.pageIndex]!.object
          }
          const idx = dirs.findIndex((dir) => dir[0] === request.directoryId[0])
          active += 1
          peak = Math.max(peak, active)
          started.push(idx)
          startedSignals[idx]!.resolve()
          try {
            await gates[idx]!.promise
            return pageSets[idx]![request.pageIndex]!.object
          } finally {
            active -= 1
          }
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Launch 4 loadDirectory + 2 browsePage concurrently against a budget of 2.
      const tasks = [
        client.loadDirectory(dirs[0]!),
        client.loadDirectory(dirs[1]!),
        client.loadDirectory(dirs[2]!),
        client.loadDirectory(dirs[3]!),
        client.browsePage(dirs[4]!, 0),
        client.browsePage(dirs[5]!, 0),
      ]
      await Promise.all([startedSignals[0]!.promise, startedSignals[1]!.promise])
      expect(started).toEqual([0, 1])
      expect(peak).toBe(2)

      // Browse session queues behind active primary work, runs page 0 ahead of
      // queued loads, and its speculative page-1 prefetch yields while loads wait.
      const sessionBrowse0 = session.browsePage(prefetchDir, 0)

      // Releasing active loads grants queued interactive browsePage requests first.
      gates[0]!.resolve()
      gates[1]!.resolve()
      await Promise.all([startedSignals[4]!.promise, startedSignals[5]!.promise])
      expect(started).toEqual([0, 1, 4, 5])
      expect(peak).toBe(2)

      // Releasing interactive browse requests admits sessionBrowse0 (interactive)
      // while its speculative page-1 prefetch yields to the still-queued load calls.
      gates[4]!.resolve()
      gates[5]!.resolve()
      await sessionBrowse0
      await Promise.all([startedSignals[2]!.promise, startedSignals[3]!.promise])
      expect(prefetchRequests).toEqual([0])
      expect(started).toEqual([0, 1, 4, 5, 2, 3])
      expect(peak).toBe(2)

      gates[2]!.resolve()
      gates[3]!.resolve()
      await Promise.all(tasks)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('prevents continuous interactive browse bursts from starving a queued loadDirectory', async () => {
    const fixture = createSignedCatalogFixture()
    const holdDir = signedCatalogIdentity(0x20)
    const loadDir = signedCatalogIdentity(0x21)
    const browseDirs = Array.from({ length: 4 }, (_, i) => signedCatalogIdentity(0x22 + i))
    const allDirs = [holdDir, loadDir, ...browseDirs]
    const pageSets = await Promise.all(
      allDirs.map((dir, i) => buildPages(fixture, dir, signedCatalogIdentity(0x40 + i), 1, 0x60 + i * 4)),
    )

    const startedSignals = allDirs.map(() => deferred<void>())
    const gates = allDirs.map(() => deferred<void>())
    const started: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          const idx = allDirs.findIndex((dir) => dir[0] === request.directoryId[0])
          started.push(idx)
          startedSignals[idx]!.resolve()
          await gates[idx]!.promise
          return pageSets[idx]![request.pageIndex]!.object
        },
      },
    })

    try {
      const hold = client.loadDirectory(holdDir)
      await startedSignals[0]!.promise
      expect(started).toEqual([0])

      // Queue 1 background loadDirectory and 4 interactive browsePage calls.
      const queuedLoad = client.loadDirectory(loadDir)
      const queuedBrowses = browseDirs.map((dir) => client.browsePage(dir, 0))

      // First slot goes to interactive browse[0] (index 2).
      gates[0]!.resolve()
      await startedSignals[2]!.promise
      expect(started).toEqual([0, 2])

      // Because maximumConcurrentLoads === 1, after 1 consecutive interactive grant the
      // fairness counter admits queued loadDirectory (index 1) before browse[1..3].
      gates[2]!.resolve()
      await startedSignals[1]!.promise
      expect(started).toEqual([0, 2, 1])

      // Complete everything cleanly.
      gates[1]!.resolve()
      gates[3]!.resolve()
      gates[4]!.resolve()
      gates[5]!.resolve()
      await Promise.all([hold, queuedLoad, ...queuedBrowses])
      expect(started).toEqual([0, 2, 1, 3, 4, 5])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('dequeues aborted waiters immediately without consuming a slot and rejects queued waiters on close', async () => {
    const fixture = createSignedCatalogFixture()
    const dirHold = signedCatalogIdentity(0x50)
    const dirCancel = signedCatalogIdentity(0x51)
    const dirNext = signedCatalogIdentity(0x52)
    const dirClose = signedCatalogIdentity(0x53)
    const allDirs = [dirHold, dirCancel, dirNext, dirClose]
    const pageSets = await Promise.all(
      allDirs.map((dir, i) => buildPages(fixture, dir, signedCatalogIdentity(0x70 + i), 1, 0x80 + i * 4)),
    )

    const holdStarted = deferred<void>()
    const nextStarted = deferred<void>()
    const holdGate = deferred<void>()
    const nextGate = deferred<void>()
    const started: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          const idx = allDirs.findIndex((dir) => dir[0] === request.directoryId[0])
          started.push(idx)
          if (idx === 0) {
            holdStarted.resolve()
            await holdGate.promise
          }
          if (idx === 2) {
            nextStarted.resolve()
            await nextGate.promise
          }
          return pageSets[idx]![request.pageIndex]!.object
        },
      },
    })

    const hold = client.loadDirectory(dirHold)
    await holdStarted.promise

    const cancelController = new AbortController()
    const cancelledBrowse = client.browsePage(dirCancel, 0, { signal: cancelController.signal })
    const nextBrowse = client.browsePage(dirNext, 0)
    const queuedForClose = client.loadDirectory(dirClose)

    // Cancelling a queued browse rejects immediately and removes it from the queue.
    cancelController.abort(new DOMException('Navigated away', 'AbortError'))
    await expect(cancelledBrowse).rejects.toMatchObject({ name: 'AbortError' })

    // Releasing hold goes directly to dirNext without touching dirCancel.
    holdGate.resolve()
    await hold
    await nextStarted.promise
    expect(started).toEqual([0, 2])

    // Closing while dirNext is active and dirClose is queued rejects dirClose immediately.
    client.close()
    await expect(queuedForClose).rejects.toMatchObject({ name: 'AbortError' })
    nextGate.resolve()
    await expect(nextBrowse).rejects.toMatchObject({ name: 'AbortError' })
    fixture.close()
  })

  it('serves a queued browsePage from committed or failure state upon wakeup without issuing a redundant RPC', async () => {
    const fixture = createSignedCatalogFixture()
    const dirCommit = signedCatalogIdentity(0x60)
    const dirFail = signedCatalogIdentity(0x61)
    const commitPages = await buildPages(fixture, dirCommit, signedCatalogIdentity(0x80), 2, 0x10)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirFail,
      signedCatalogIdentity(0x81),
      5_000n,
    )

    const commitPage1Gate = deferred<void>()
    const commitPage1Started = deferred<void>()
    const failPage0Gate = deferred<void>()
    const failPage0Started = deferred<void>()
    let commitFetches = 0
    let failFetches = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirCommit[0]) {
            commitFetches += 1
            if (request.pageIndex === 1) {
              commitPage1Started.resolve()
              await commitPage1Gate.promise
            }
            return commitPages[request.pageIndex]!.object
          }
          failFetches += 1
          failPage0Started.resolve()
          await failPage0Gate.promise
          return failureObject
        },
      },
    })

    try {
      // Scenario 1: loadDirectory(dirCommit) occupies the sole primary slot while browsePage(dirCommit, 0) queues.
      const loadCommit = client.loadDirectory(dirCommit)
      await commitPage1Started.promise

      const queuedBrowseCommit = client.browsePage(dirCommit, 0)

      commitPage1Gate.resolve()
      await loadCommit
      const page0 = await queuedBrowseCommit
      expect(page0.pageIndex).toBe(0)
      // Only page 0 + page 1 from loadDirectory were fetched; queued browsePage issued 0 extra RPCs.
      expect(commitFetches).toBe(2)

      // Scenario 2: loadDirectory(dirFail) occupies the sole slot and fails while browsePage(dirFail, 0) queues.
      const loadFail = client.loadDirectory(dirFail)
      await failPage0Started.promise

      const queuedBrowseFail = client.browsePage(dirFail, 0)

      failPage0Gate.resolve()
      await expect(loadFail).rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(queuedBrowseFail).rejects.toBeInstanceOf(DirectoryFailureError)
      // Only loadDirectory's single page-0 RPC ran; queued browsePage observed the persisted failure.
      expect(failFetches).toBe(1)
    } finally {
      client.close()
      fixture.close()
    }
  })
})
