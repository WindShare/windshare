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
