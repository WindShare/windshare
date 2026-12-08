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
    const browseSession4 = client.createBrowseSession()
    const browseSession5 = client.createBrowseSession()
    try {
      // Launch 4 loadDirectory + 2 browsePage concurrently against a budget of 2.
      const tasks = [
        client.loadDirectory(dirs[0]!),
        client.loadDirectory(dirs[1]!),
        client.loadDirectory(dirs[2]!),
        client.loadDirectory(dirs[3]!),
        browseSession4.browsePage(dirs[4]!, 0),
        browseSession5.browsePage(dirs[5]!, 0),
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
      browseSession4.cancel()
      browseSession5.cancel()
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

    const browseSessions = browseDirs.map(() => client.createBrowseSession())
    try {
      const hold = client.loadDirectory(holdDir)
      await startedSignals[0]!.promise
      expect(started).toEqual([0])

      // Queue 1 background loadDirectory and 4 interactive browsePage calls.
      const queuedLoad = client.loadDirectory(loadDir)
      const queuedBrowses = browseDirs.map((dir, index) => browseSessions[index]!.browsePage(dir, 0))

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
      for (const session of browseSessions) session.cancel()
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

    const cancelSession = client.createBrowseSession()
    const nextSession = client.createBrowseSession()
    const cancelController = new AbortController()
    const cancelledBrowse = cancelSession.browsePage(dirCancel, 0, { signal: cancelController.signal })
    const nextBrowse = nextSession.browsePage(dirNext, 0)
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
    cancelSession.cancel()
    nextSession.cancel()
    await expect(queuedForClose).rejects.toMatchObject({ name: 'AbortError' })
    nextGate.resolve()
    await expect(nextBrowse).rejects.toMatchObject({ name: 'AbortError' })
    fixture.close()
  })

  it('serves a queued browsePage from committed or failure state upon wakeup without issuing a redundant RPC', async () => {
    const fixture = createSignedCatalogFixture()
    const dirCommit = signedCatalogIdentity(0x60)
    const dirHold = signedCatalogIdentity(0x62)
    const dirFail = signedCatalogIdentity(0x61)
    const commitPages = await buildPages(fixture, dirCommit, signedCatalogIdentity(0x80), 2, 0x10)
    const holdPages = await buildPages(fixture, dirHold, signedCatalogIdentity(0x82), 1, 0x30)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirFail,
      signedCatalogIdentity(0x81),
      5_000n,
    )

    const commitPage1Gate = deferred<void>()
    const commitPage1Started = deferred<void>()
    const holdGate = deferred<void>()
    const holdStarted = deferred<void>()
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
          if (request.directoryId[0] === dirHold[0]) {
            holdStarted.resolve()
            await holdGate.promise
            return holdPages[0]!.object
          }
          failFetches += 1
          failPage0Started.resolve()
          await failPage0Gate.promise
          return failureObject
        },
      },
    })

    const holdSession = client.createBrowseSession()
    const session = client.createBrowseSession()
    try {
      // Scenario 1: loadDirectory(dirCommit) commits while browsePage(dirCommit, 0) waits in queue;
      // waking after commit serves from committed storage with 0 extra RPCs.
      const loadCommit = client.loadDirectory(dirCommit)
      await commitPage1Started.promise

      const holdBrowse = holdSession.browsePage(dirHold, 0)
      const queuedBrowseCommit = session.browsePage(dirCommit, 0)

      commitPage1Gate.resolve()
      await Promise.all([loadCommit, holdStarted.promise])
      holdGate.resolve()
      await holdBrowse
      const page0 = await queuedBrowseCommit
      expect(page0.pageIndex).toBe(0)
      // Only page 0 + page 1 from loadDirectory were fetched; queued browsePage issued 0 extra RPCs.
      expect(commitFetches).toBe(2)

      // Scenario 2: loadDirectory(dirFail) occupies the sole slot and fails while browsePage(dirFail, 0) queues.
      const loadFail = client.loadDirectory(dirFail)
      await failPage0Started.promise

      const queuedBrowseFail = session.browsePage(dirFail, 0)

      failPage0Gate.resolve()
      await expect(loadFail).rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(queuedBrowseFail).rejects.toBeInstanceOf(DirectoryFailureError)
      // Only loadDirectory's single page-0 RPC ran; queued browsePage observed the persisted failure.
      expect(failFetches).toBe(1)
    } finally {
      holdSession.cancel()
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('catalog per-page wire slot admission and shared flight ownership', () => {
  it('admits interactive browsePage between pages of 4 concurrent multi-page loadDirectory calls', async () => {
    const fixture = createSignedCatalogFixture()
    const loadDirs = Array.from({ length: 4 }, (_, i) => signedCatalogIdentity(0x70 + i))
    const browseDir = signedCatalogIdentity(0x79)
    const loadPageSets = await Promise.all(
      loadDirs.map((dir, i) => buildPages(fixture, dir, signedCatalogIdentity(0x90 + i), 4, 0x10 + i * 8)),
    )
    const browsePages = await buildPages(fixture, browseDir, signedCatalogIdentity(0x99), 1, 0x70)

    const page1Started = loadDirs.map(() => deferred<void>())
    const page1Gates = loadDirs.map(() => deferred<void>())
    const browseStarted = deferred<void>()
    const releaseBrowse = deferred<void>()
    const dir0Page2Started = deferred<void>()
    const events: string[] = []
    let activeWire = 0
    let peakWire = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          activeWire += 1
          peakWire = Math.max(peakWire, activeWire)
          try {
            if (request.directoryId[0] === browseDir[0]) {
              events.push('browse#0')
              browseStarted.resolve()
              await releaseBrowse.promise
              return browsePages[request.pageIndex]!.object
            }
            const idx = loadDirs.findIndex((dir) => dir[0] === request.directoryId[0])
            if (request.pageIndex === 1) {
              page1Started[idx]!.resolve()
              await page1Gates[idx]!.promise
            } else if (idx === 0 && request.pageIndex === 2) {
              events.push('dir0#2')
              dir0Page2Started.resolve()
            }
            return loadPageSets[idx]![request.pageIndex]!.object
          } finally {
            activeWire -= 1
          }
        },
      },
    })

    const session = client.createBrowseSession()
    const loads: Promise<unknown>[] = []
    try {
      for (const dir of loadDirs) {
        loads.push(client.loadDirectory(dir))
      }
      await Promise.all(page1Started.map((gate) => gate.promise))
      expect(peakWire).toBe(4)

      // Interactive browse queues while all 4 wire slots are held by page 1 of the 4 loads.
      const interactiveBrowse = session.browsePage(browseDir, 0)

      // Completing just ONE page RPC on load 0 admits interactive browse immediately,
      // ahead of load 0's own page 2 and while loads 1..3 remain stalled mid-directory.
      page1Gates[0]!.resolve()
      await browseStarted.promise
      expect(events).toEqual(['browse#0'])
      expect(peakWire).toBe(4)

      releaseBrowse.resolve()
      const browsed = await interactiveBrowse
      expect(browsed.pageIndex).toBe(0)

      await dir0Page2Started.promise
      expect(events).toEqual(['browse#0', 'dir0#2'])
      for (let i = 1; i < page1Gates.length; i += 1) {
        page1Gates[i]!.resolve()
      }
      const committed = await Promise.all(loads)
      expect(committed.map((dir) => (dir as { pageCount: number }).pageCount)).toEqual([4, 4, 4, 4])
      expect(peakWire).toBe(4)
    } finally {
      session.cancel()
      client.close()
      await Promise.allSettled(loads)
      fixture.close()
    }
  })

  it('maintains single wire-slot ownership on shared flights across browsePage, prefetch, and loadDirectory cancellations', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa0)
    const dirB = signedCatalogIdentity(0xa1)
    const dirC = signedCatalogIdentity(0xa2)
    const dirD = signedCatalogIdentity(0xa3)
    const dirE = signedCatalogIdentity(0xa4)
    const pagesA = await buildPages(fixture, dirA, signedCatalogIdentity(0xb0), 2, 0x10)
    const pagesB = await buildPages(fixture, dirB, signedCatalogIdentity(0xb1), 1, 0x20)
    const pagesC = await buildPages(fixture, dirC, signedCatalogIdentity(0xb2), 1, 0x30)
    const pagesD = await buildPages(fixture, dirD, signedCatalogIdentity(0xb3), 1, 0x40)
    const pagesE = await buildPages(fixture, dirE, signedCatalogIdentity(0xb4), 4, 0x50)

    // Case 1: browsePage launches dirA#1, loadDirectory joins it, browsePage aborts ->
    // dirA#1 still holds only 1/2 wire slots so browsePage(dirB, 0) runs immediately.
    const a1Started = deferred<void>()
    const releaseA1 = deferred<void>()
    const clientDoubleCount = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 2,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirB[0]) return pagesB[0]!.object
          if (request.pageIndex === 1) {
            a1Started.resolve()
            await releaseA1.promise
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })
    const sessionA = clientDoubleCount.createBrowseSession()
    const sessionB = clientDoubleCount.createBrowseSession()
    try {
      await sessionA.browsePage(dirA, 0)
      const browseAbort = new AbortController()
      const browseA1 = sessionA.browsePage(dirA, 1, { signal: browseAbort.signal })
      await a1Started.promise

      const loadA = clientDoubleCount.loadDirectory(dirA)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()

      browseAbort.abort(new DOMException('Navigated away', 'AbortError'))
      await expect(browseA1).rejects.toMatchObject({ name: 'AbortError' })

      // Must complete immediately on slot 2/2 while dirA#1 stays blocked for loadA.
      const pageB0 = await sessionB.browsePage(dirB, 0)
      expect(pageB0.pageIndex).toBe(0)

      releaseA1.resolve()
      expect((await loadA).pageCount).toBe(2)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      clientDoubleCount.close()
    }

    // Case 2: loadDirectory launches dirC#0 at limit=1, browsePage joins it, loadDirectory aborts ->
    // the still-active dirC#0 flight keeps owning slot 1/1 so dirD#0 never overflows concurrency.
    const c0Started = deferred<void>()
    const releaseC0 = deferred<void>()
    let activeCase2 = 0
    let peakCase2 = 0
    const clientPhantom = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          activeCase2 += 1
          peakCase2 = Math.max(peakCase2, activeCase2)
          try {
            if (request.directoryId[0] === dirC[0]) {
              c0Started.resolve()
              await releaseC0.promise
              return pagesC[0]!.object
            }
            return pagesD[0]!.object
          } finally {
            activeCase2 -= 1
          }
        },
      },
    })
    const sessionC = clientPhantom.createBrowseSession()
    const sessionD = clientPhantom.createBrowseSession()
    try {
      const loadAbort = new AbortController()
      const loadC = clientPhantom.loadDirectory(dirC, { signal: loadAbort.signal })
      await c0Started.promise

      const browseC0 = sessionC.browsePage(dirC, 0)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()

      loadAbort.abort(new DOMException('Download paused', 'AbortError'))
      await expect(loadC).rejects.toMatchObject({ name: 'AbortError' })

      const browseD0 = sessionD.browsePage(dirD, 0)
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()
      expect(peakCase2).toBe(1)

      releaseC0.resolve()
      const [pageC0, pageD0] = await Promise.all([browseC0, browseD0])
      expect(pageC0.pageIndex).toBe(0)
      expect(pageD0.pageIndex).toBe(0)
      expect(peakCase2).toBe(1)
    } finally {
      sessionC.cancel()
      sessionD.cancel()
      clientPhantom.close()
    }

    // Case 3: BrowseSession prefetch on dirE#1 joined by loadDirectory keeps full 3-way pipeline window.
    const e1Started = deferred<void>()
    const e2Started = deferred<void>()
    const e3Started = deferred<void>()
    const releaseE = deferred<void>()
    const clientPrefetchWindow = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 1) {
            e1Started.resolve()
            await releaseE.promise
          } else if (request.pageIndex === 2) {
            e2Started.resolve()
            await releaseE.promise
          } else if (request.pageIndex === 3) {
            e3Started.resolve()
            await releaseE.promise
          }
          return pagesE[request.pageIndex]!.object
        },
      },
    })
    const session = clientPrefetchWindow.createBrowseSession()
    try {
      await session.browsePage(dirE, 0)
      await e1Started.promise

      const loadE = clientPrefetchWindow.loadDirectory(dirE)
      // All 3 speculative slots (pages 1, 2, 3) run concurrently without double-counting page 1.
      await Promise.all([e2Started.promise, e3Started.promise])
      session.cancel()

      releaseE.resolve()
      expect((await loadE).pageCount).toBe(4)
    } finally {
      session.cancel()
      clientPrefetchWindow.close()
      fixture.close()
    }
  })
})
