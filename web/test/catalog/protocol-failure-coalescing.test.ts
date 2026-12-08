import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
} from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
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

function encodeDirectoryFailure(
  shareInstance: Uint8Array<ArrayBuffer>,
  directoryId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
): Uint8Array<ArrayBuffer> {
  const fields = new Map<number, unknown>([
    [0, 2n],
    [1, shareInstance],
    [2, directoryId],
    [3, attemptId],
    [4, 0x2002n],
    [5, false],
    [6, null],
  ])
  return Uint8Array.from(encode(fields, rfc8949EncodeOptions))
}

describe('unified intrinsic wire validation and idempotent terminal failProtocol', () => {
  it('intercepts continuation-page intrinsic violations inside the wire flight before releasing its slot', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xc1)
    const generation = signedCatalogIdentity(0xd1)
    const page0 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 0,
      pageCount: 4,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x11), name: 'a.txt', expectedSize: 1n }],
    })
    const page1 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 1,
      pageCount: 4,
      previousCommitment: page0.commitment,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x12), name: 'b.txt', expectedSize: 1n }],
    })
    // Intrinsic violation on continuation page 2 (portable sibling name collision).
    const badPage2 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 2,
      pageCount: 4,
      previousCommitment: page1.commitment,
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0x13), name: 'README.txt', expectedSize: 1n },
        { kind: 'file', id: signedCatalogIdentity(0x14), name: 'readme.txt', expectedSize: 1n },
      ],
    })
    const page3 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 3,
      pageCount: 4,
      previousCommitment: badPage2.commitment,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x15), name: 'z.txt', expectedSize: 1n }],
    })
    const objects = [page0.object, page1.object, badPage2.object, page3.object]
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    const failRecorded = deferred<void>()
    const fetched: number[] = []
    const protocolFailures: unknown[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 2,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
          }
          return objects[request.pageIndex]!
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
          failRecorded.resolve()
        },
      },
    })

    try {
      const loading = client.loadDirectory(dirId)
      await page1Started.promise
      // Page 2 fails intrinsic validation immediately in #executeWireFetch even while page 1 is stalled,
      // and transitions the client into protocol-failed before releasing slot 2 so page 3 is never dispatched.
      await failRecorded.promise
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(fetched).toEqual([0, 1, 2])

      releasePage1.resolve()
      await expect(loading).rejects.toSatisfy(
        (error: unknown) => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(fetched).toEqual([0, 1, 2])
      expect(protocolFailures).toHaveLength(1)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('coalesces concurrent protocol violations into a single operations.failProtocol call and fails closed afterward', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xc2)
    const otherDirId = signedCatalogIdentity(0xc3)
    const generation = signedCatalogIdentity(0xd2)
    const page0 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 0,
      pageCount: 3,
      previousCommitment: new Uint8Array(32),
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x21), name: 'a.txt', expectedSize: 1n }],
    })
    const page1 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 1,
      pageCount: 3,
      previousCommitment: page0.commitment,
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x22), name: 'b.txt', expectedSize: 1n }],
    })
    // Cross-page omittedCount violation: passes single-page intrinsic checks so every joined caller observes it.
    const badPage2 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 2,
      pageCount: 3,
      previousCommitment: page1.commitment,
      omittedCount: 9n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x23), name: 'c.txt', expectedSize: 1n }],
    })
    const otherPage0 = await fixture.sealPage({
      directoryId: otherDirId,
      generation: signedCatalogIdentity(0xd3),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x24), name: 'ok.txt', expectedSize: 1n }],
    })

    const page2Started = deferred<void>()
    const releasePage2 = deferred<void>()
    const failEntered = deferred<void>()
    const releaseFail = deferred<void>()
    const protocolFailures: unknown[] = []
    let fetchCount = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetchCount += 1
          if (request.directoryId[0] === otherDirId[0]) return otherPage0.object
          if (request.pageIndex === 0) return page0.object
          if (request.pageIndex === 1) return page1.object
          page2Started.resolve()
          await releasePage2.promise
          return badPage2.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
          failEntered.resolve()
          await releaseFail.promise
        },
      },
    })

    const browseA = client.createBrowseSession()
    const browseB = client.createBrowseSession()
    try {
      // Seed browse cache for otherDirId so we can assert share-wide browse invalidation.
      await browseA.browsePage(otherDirId, 0)
      await browseA.browsePage(dirId, 0)
      expect(browseA.peekCachedPage(otherDirId, 0)).toBeDefined()

      // Launch three concurrent callers sharing the same violating continuation flight dirId#2.
      const loadTask = client.loadDirectory(dirId)
      const scanTask = client.scanDirectoryUnordered(dirId, () => 'continue')
      const browseTask = browseB.browsePage(dirId, 2)
      await page2Started.promise
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      let settledBeforeFailRelease = false
      const trackedLoad = loadTask.catch((error: unknown) => {
        settledBeforeFailRelease = true
        return error
      })
      const trackedScan = scanTask.catch((error: unknown) => {
        settledBeforeFailRelease = true
        return error
      })
      const trackedBrowse = browseTask.catch((error: unknown) => {
        settledBeforeFailRelease = true
        return error
      })

      releasePage2.resolve()
      await failEntered.promise
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()

      // Every caller must await the single async failProtocol teardown before rejecting.
      expect(protocolFailures).toHaveLength(1)
      expect(settledBeforeFailRelease).toBe(false)
      expect(browseA.peekCachedPage(otherDirId, 0)).toBeUndefined()

      releaseFail.resolve()
      const [loadError, scanError, browseError] = await Promise.all([
        trackedLoad,
        trackedScan,
        trackedBrowse,
      ])
      expect(loadError).toBeInstanceOf(CatalogClientError)
      expect((loadError as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
      expect(scanError).toBeInstanceOf(CatalogClientError)
      expect((scanError as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
      expect(browseError).toBeInstanceOf(CatalogClientError)
      expect((browseError as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
      expect(protocolFailures).toHaveLength(1)

      // Subsequent operations on the protocol-failed client fail closed without dispatching wire RPCs.
      const fetchCountAfterFail = fetchCount
      await expect(client.loadDirectory(otherDirId)).rejects.toBeInstanceOf(CatalogClientError)
      await expect(browseA.browsePage(otherDirId, 0)).rejects.toBeInstanceOf(CatalogClientError)
      await expect(client.scanDirectoryUnordered(otherDirId, () => 'continue')).rejects.toBeInstanceOf(
        CatalogClientError,
      )
      await expect(client.findEntry(otherDirId, 'ok.txt')).rejects.toBeInstanceOf(CatalogClientError)
      expect(fetchCount).toBe(fetchCountAfterFail)
      expect(protocolFailures).toHaveLength(1)
    } finally {
      browseA.cancel()
      browseB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('detaches every concurrently failing wire flight while invoking operations.failProtocol once', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xc4)
    const dirB = signedCatalogIdentity(0xc5)
    const badPageA = await fixture.sealPage({
      directoryId: dirA,
      generation: signedCatalogIdentity(0xd4),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0x31), name: 'z.txt', expectedSize: 1n },
        { kind: 'file', id: signedCatalogIdentity(0x32), name: 'a.txt', expectedSize: 1n },
      ],
    })
    const badPageB = await fixture.sealPage({
      directoryId: dirB,
      generation: signedCatalogIdentity(0xd5),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: fixture.descriptor.syntheticRoot, name: 'root-cycle.txt', expectedSize: 1n },
      ],
    })
    const bothStarted = [deferred<void>(), deferred<void>()]
    const releaseBoth = deferred<void>()
    const failEntered = deferred<void>()
    const releaseFail = deferred<void>()
    const protocolFailures: unknown[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 2,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirA[0]) {
            bothStarted[0]!.resolve()
            await releaseBoth.promise
            return badPageA.object
          }
          bothStarted[1]!.resolve()
          await releaseBoth.promise
          return badPageB.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
          failEntered.resolve()
          await releaseFail.promise
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      const browseA = sessionA.browsePage(dirA, 0).catch((error: unknown) => error)
      const browseB = sessionB.browsePage(dirB, 0).catch((error: unknown) => error)
      await Promise.all([bothStarted[0]!.promise, bothStarted[1]!.promise])

      releaseBoth.resolve()
      await failEntered.promise
      // Let both concurrent flights finish sha256 decoding and enter failProtocol while teardown is pending.
      await new Promise((resolve) => setTimeout(resolve, 10))
      expect(protocolFailures).toHaveLength(1)

      releaseFail.resolve()
      const [errA, errB] = await Promise.all([browseA, browseB])
      expect(errA).toBeInstanceOf(CatalogClientError)
      expect((errA as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
      expect(((errA as CatalogClientError).cause as Error).message).toContain('canonical-name order')
      expect(errB).toBeInstanceOf(CatalogClientError)
      expect((errB as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
      expect(((errB as CatalogClientError).cause as Error).message).toContain('synthetic-root identity')
      expect(protocolFailures).toHaveLength(1)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })
})

type SpeculativeRaceMode = 'discovery' | 'findEntry' | 'abortDuringTeardown'

function startSpeculativeRaceTask(
  mode: SpeculativeRaceMode,
  client: CatalogClient,
  scanDir: Uint8Array<ArrayBuffer>,
  visitedPages: number[],
  abortSignal: AbortSignal,
): Promise<unknown> {
  if (mode === 'discovery') {
    return client.createDiscoverySession().scanDirectoryUnordered(scanDir, (page) => {
      visitedPages.push(page.pageIndex)
      return page.pageIndex === 1 ? 'stop' : 'continue'
    })
  }
  if (mode === 'findEntry') {
    return client.findEntry(scanDir, 'b.txt')
  }
  return client.scanDirectoryUnordered(
    scanDir,
    (page) => {
      visitedPages.push(page.pageIndex)
      return page.pageIndex === 1 ? 'stop' : 'continue'
    },
    { signal: abortSignal },
  )
}

async function sealSpeculativeRaceFixture() {
  const fixture = createSignedCatalogFixture()
  const committedDir = signedCatalogIdentity(0xc6)
  const scanDir = signedCatalogIdentity(0xc7)
  const sharedNodeId = signedCatalogIdentity(0x41)
  const committedPage0 = await fixture.sealPage({
    directoryId: committedDir,
    generation: signedCatalogIdentity(0xd6),
    pageIndex: 0,
    pageCount: 1,
    previousCommitment: new Uint8Array(32),
    entries: [{ kind: 'file', id: sharedNodeId, name: 'owned.txt', expectedSize: 1n }],
  })
  const scanGen = signedCatalogIdentity(0xd7)
  const scanPage0 = await fixture.sealPage({
    directoryId: scanDir,
    generation: scanGen,
    pageIndex: 0,
    pageCount: 3,
    previousCommitment: new Uint8Array(32),
    entries: [{ kind: 'file', id: signedCatalogIdentity(0x42), name: 'a.txt', expectedSize: 1n }],
  })
  // Carries sharedNodeId from committedDir to prove delivery fails closed before
  // visitor execution instead of silently bypassing nodeOwner on #protocolFailed.
  const scanPage1 = await fixture.sealPage({
    directoryId: scanDir,
    generation: scanGen,
    pageIndex: 1,
    pageCount: 3,
    previousCommitment: scanPage0.commitment,
    entries: [{ kind: 'file', id: sharedNodeId, name: 'b.txt', expectedSize: 1n }],
  })
  const badScanPage2 = await fixture.sealPage({
    directoryId: scanDir,
    generation: scanGen,
    pageIndex: 2,
    pageCount: 3,
    previousCommitment: scanPage1.commitment,
    entries: [
      { kind: 'file', id: signedCatalogIdentity(0x43), name: 'README.txt', expectedSize: 1n },
      { kind: 'file', id: signedCatalogIdentity(0x44), name: 'readme.txt', expectedSize: 1n },
    ],
  })
  return { fixture, committedDir, scanDir, committedPage0, scanPage0, scanPage1, badScanPage2 }
}

describe('directory-scan speculative failure boundaries', () => {
  it('fails closed in discovery scan and findEntry after speculative page failProtocol and awaits async teardown', async () => {
    const data = await sealSpeculativeRaceFixture()
    const runSpeculativeRace = async (mode: SpeculativeRaceMode): Promise<void> => {
      const page1Started = deferred<void>()
      const releasePage1 = deferred<void>()
      const failEntered = deferred<void>()
      const releaseFail = deferred<void>()
      const protocolFailures: unknown[] = []
      const visitedPages: number[] = []
      const abortController = new AbortController()

      const client = new CatalogClient({
        descriptor: data.fixture.descriptor,
        maximumConcurrentLoads: 3,
        store: new MemoryCatalogPageStore(),
        operations: {
          fetchPage: async (request) => {
            if (request.directoryId[0] === data.committedDir[0]) return data.committedPage0.object
            if (request.pageIndex === 0) return data.scanPage0.object
            if (request.pageIndex === 1) {
              page1Started.resolve()
              await releasePage1.promise
              return data.scanPage1.object
            }
            return data.badScanPage2.object
          },
          failProtocol: async (reason) => {
            protocolFailures.push(reason)
            failEntered.resolve()
            await releaseFail.promise
          },
        },
      })

      try {
        if (mode === 'discovery') {
          await client.loadDirectory(data.committedDir)
        }
        let settledBeforeFailRelease = false
        const task = startSpeculativeRaceTask(
          mode,
          client,
          data.scanDir,
          visitedPages,
          abortController.signal,
        ).then(
          (value) => {
            settledBeforeFailRelease = true
            return { ok: true as const, value }
          },
          (error: unknown) => {
            settledBeforeFailRelease = true
            return { ok: false as const, error }
          },
        )

        await page1Started.promise
        await failEntered.promise
        releasePage1.resolve()
        for (let turn = 0; turn < 8; turn += 1) await Promise.resolve()

        if (mode === 'abortDuringTeardown') {
          expect(settledBeforeFailRelease).toBe(false)
          const abortReason = new DOMException('Caller aborted during teardown', 'AbortError')
          abortController.abort(abortReason)
          const aborted = await task
          expect(aborted.ok).toBe(false)
          if (!aborted.ok) expect(aborted.error).toBe(abortReason)
          releaseFail.resolve()
          return
        }

        expect(settledBeforeFailRelease).toBe(false)
        if (mode === 'discovery') expect(visitedPages).toEqual([0])

        releaseFail.resolve()
        const outcome = await task
        expect(outcome.ok).toBe(false)
        if (!outcome.ok) {
          expect(outcome.error).toBeInstanceOf(CatalogClientError)
          expect((outcome.error as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
        }
        expect(protocolFailures).toHaveLength(1)
      } finally {
        releasePage1.resolve()
        releaseFail.resolve()
        client.close()
      }
    }

    try {
      await runSpeculativeRace('discovery')
      await runSpeculativeRace('findEntry')
      await runSpeculativeRace('abortDuringTeardown')
    } finally {
      data.fixture.close()
    }
  })

  it('preserves early-stop success when a speculative continuation page fails with a transient non-protocol error', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xca)
    const generation = signedCatalogIdentity(0xda)
    const page0 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 0,
      pageCount: 3,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x61), name: 'a.txt', expectedSize: 1n }],
    })
    const page1 = await fixture.sealPage({
      directoryId: dirId,
      generation,
      pageIndex: 1,
      pageCount: 3,
      previousCommitment: page0.commitment,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x62), name: 'b.txt', expectedSize: 1n }],
    })
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    const page2Rejected = deferred<void>()
    const protocolFailures: unknown[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 3,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) return page0.object
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
            return page1.object
          }
          page2Rejected.resolve()
          throw new Error('transient stream reset')
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    try {
      const lookup = client.findEntry(dirId, 'b.txt')
      await Promise.all([page1Started.promise, page2Rejected.promise])
      for (let turn = 0; turn < 4; turn += 1) await Promise.resolve()

      releasePage1.resolve()
      const match = await lookup
      expect(match?.entry.name).toBe('b.txt')
      expect(match?.page.pageIndex).toBe(1)
      expect(protocolFailures).toEqual([])
    } finally {
      releasePage1.resolve()
      client.close()
      fixture.close()
    }
  })
})

describe('directory-scan close and first-page fail-closed guards', () => {
  it('fails closed on close or protocol failure during cached-page, claimEntry, and first-page delivery', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xc8)
    const dirB = signedCatalogIdentity(0xc9)
    const genA = signedCatalogIdentity(0xd8)
    const pageA0 = await fixture.sealPage({
      directoryId: dirA,
      generation: genA,
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: new Uint8Array(32),
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x51), name: 'a.txt', expectedSize: 1n }],
    })
    const pageA1 = await fixture.sealPage({
      directoryId: dirA,
      generation: genA,
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: pageA0.commitment,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0x52), name: 'b.txt', expectedSize: 1n }],
    })
    const badDirBPage0 = await fixture.sealPage({
      directoryId: dirB,
      generation: signedCatalogIdentity(0xd9),
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      entries: [
        { kind: 'file', id: signedCatalogIdentity(0x53), name: 'z.txt', expectedSize: 1n },
        { kind: 'file', id: signedCatalogIdentity(0x54), name: 'a.txt', expectedSize: 1n },
      ],
    })
    const dirAFailure = encodeDirectoryFailure(
      fixture.descriptor.shareInstance,
      dirA,
      signedCatalogIdentity(0xda),
    )

    try {
      // 1. Cached-page scan: closing inside onPage + returning 'stop' finishes cleanly
      // (matching scanCommitted), while returning 'continue' fails closed before the next page.
      for (const action of ['stop', 'continue'] as const) {
        const client = new CatalogClient({
          descriptor: fixture.descriptor,
          store: new MemoryCatalogPageStore(),
          operations: {
            fetchPage: async (request) =>
              request.pageIndex === 0 ? pageA0.object : pageA1.object,
          },
        })
        const browse = client.createBrowseSession()
        try {
          await browse.browsePage(dirA, 0)
          await browse.browsePage(dirA, 1)
          const seen: number[] = []
          const scanPromise = client.scanDirectoryUnordered(dirA, (page) => {
            seen.push(page.pageIndex)
            if (page.pageIndex === 0) client.close()
            return action
          })
          if (action === 'stop') await expect(scanPromise).resolves.toBeUndefined()
          else await expect(scanPromise).rejects.toBeInstanceOf(CatalogClientError)
          expect(seen).toEqual([0])
        } finally {
          browse.cancel()
          client.close()
        }
      }

      // 2. claimEntry fails closed via CatalogState.nodeOwner when the client closes mid-visitor.
      {
        const client = new CatalogClient({
          descriptor: fixture.descriptor,
          store: new MemoryCatalogPageStore(),
          operations: { fetchPage: async () => pageA0.object },
        })
        const browse = client.createBrowseSession()
        try {
          await browse.browsePage(dirA, 0)
          const discovery = client.createDiscoverySession()
          await expect(
            discovery.scanDirectoryUnordered(dirA, (page, ownership) => {
              client.close()
              ownership.claimEntry(page.entries[0]!)
              return 'stop'
            }),
          ).rejects.toBeInstanceOf(CatalogClientError)
        } finally {
          browse.cancel()
          client.close()
        }
      }

      // 3. Shared first-page flight: once whichever waiter runs first closes the client,
      // the remaining waiter must fail closed without delivering page 0.
      {
        const page0Started = deferred<void>()
        const releasePage0 = deferred<void>()
        const client = new CatalogClient({
          descriptor: fixture.descriptor,
          store: new MemoryCatalogPageStore(),
          operations: {
            fetchPage: async () => {
              page0Started.resolve()
              await releasePage0.promise
              return pageA0.object
            },
          },
        })
        try {
          const seenByWaiter: [number[], number[]] = [[], []]
          const makeVisitor = (slot: 0 | 1) => (page: { readonly pageIndex: number }) => {
            seenByWaiter[slot].push(page.pageIndex)
            client.close()
            return 'stop' as const
          }
          const firstScan = client.scanDirectoryUnordered(dirA, makeVisitor(0))
          await page0Started.promise
          const secondScan = client.scanDirectoryUnordered(dirA, makeVisitor(1))
          releasePage0.resolve()
          const results = await Promise.allSettled([firstScan, secondScan])
          const fulfilled = results.filter((result) => result.status === 'fulfilled')
          const rejected = results.filter(
            (result): result is PromiseRejectedResult => result.status === 'rejected',
          )
          expect(fulfilled).toHaveLength(1)
          expect(rejected).toHaveLength(1)
          expect(rejected[0]!.reason).toBeInstanceOf(CatalogClientError)
          expect([...seenByWaiter[0], ...seenByWaiter[1]]).toEqual([0])
        } finally {
          releasePage0.resolve()
          client.close()
        }
      }

      // 4. First-page DirectoryFailure settling after concurrent failProtocol must reject
      // with CatalogClientError (after teardown) rather than DirectoryFailureError.
      {
        const dirAStarted = deferred<void>()
        const releaseDirA = deferred<void>()
        const failEntered = deferred<void>()
        const releaseFail = deferred<void>()
        const client = new CatalogClient({
          descriptor: fixture.descriptor,
          maximumConcurrentLoads: 2,
          store: new MemoryCatalogPageStore(),
          operations: {
            fetchPage: async (request) => {
              if (request.directoryId[0] === dirA[0]) {
                dirAStarted.resolve()
                await releaseDirA.promise
                return dirAFailure
              }
              return badDirBPage0.object
            },
            failProtocol: async () => {
              failEntered.resolve()
              await releaseFail.promise
            },
          },
        })
        try {
          let settledBeforeFailRelease = false
          const scanA = client.scanDirectoryUnordered(dirA, () => 'continue').catch((error: unknown) => {
            settledBeforeFailRelease = true
            return error
          })
          await dirAStarted.promise
          const scanB = client.scanDirectoryUnordered(dirB, () => 'continue').catch((error: unknown) => error)
          await failEntered.promise

          releaseDirA.resolve()
          for (let turn = 0; turn < 8; turn += 1) await Promise.resolve()
          expect(settledBeforeFailRelease).toBe(false)

          releaseFail.resolve()
          const [errA, errB] = await Promise.all([scanA, scanB])
          expect(errA).toBeInstanceOf(CatalogClientError)
          expect((errA as CatalogClientError).cause).toBeInstanceOf(CatalogProtocolError)
          expect(errB).toBeInstanceOf(CatalogClientError)
        } finally {
          releaseDirA.resolve()
          releaseFail.resolve()
          client.close()
        }
      }
    } finally {
      fixture.close()
    }
  })
})
