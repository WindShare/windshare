import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
  DirectoryFailureError,
} from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import { encodeBase64Url } from '../../src/crypto/bytes'
import {
  cachedPageIndicesViaSession,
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
  options: { readonly entrySeedBase?: number; readonly omittedCount?: bigint } = {},
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  const seedBase = options.entrySeedBase ?? 0x20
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

describe('in-flight browse epoch invalidation convergence', () => {
  it('returns the committed page in 0 extra RPCs when loadDirectory supersedes an adopted in-flight browse', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x81)
    const gen1 = signedCatalogIdentity(0x91)
    const gen1Text = encodeBase64Url(gen1)
    const pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const prefetchStarted = deferred<void>()
    const releasePrefetchPage1 = deferred<void>()
    const fetched: number[] = []
    let page1Calls = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          fetched.push(request.pageIndex)
          if (request.pageIndex === 1) {
            page1Calls += 1
            if (page1Calls === 1) {
              prefetchStarted.resolve()
              await releasePrefetchPage1.promise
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
      await prefetchStarted.promise

      // Primary browse adopts the in-flight page-1 session prefetch while loadDirectory joins the same flight.
      const adoptedBrowse = session.browsePage(dirId, 1)
      const loadTask = client.loadDirectory(dirId)

      releasePrefetchPage1.resolve()
      const [committed, page1] = await Promise.all([loadTask, adoptedBrowse])

      expect(committed.generationText).toBe(gen1Text)
      expect(page1.generationText).toBe(gen1Text)
      expect(page1.pageIndex).toBe(1)
      expect(fetched).toEqual([0, 1, 2])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('invokes failProtocol when loadDirectory observes a conflicting generation for an already-browsed directory', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x82)
    const otherDir = signedCatalogIdentity(0x8e)
    const gen1 = signedCatalogIdentity(0x93)
    const gen2 = signedCatalogIdentity(0x94)
    const gen1Pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildPages(fixture, dirId, gen2, 1, { entrySeedBase: 0x50 })
    const otherPages = await buildPages(fixture, otherDir, signedCatalogIdentity(0x9e), 1, { entrySeedBase: 0x70 })
    const page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()
    const protocolFailures: unknown[] = []
    let serveGen2 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Single browse page slot lets otherDir evict dirId#0 while observedGenerations retains gen1.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === otherDir[0]) return otherPages[0]!.object
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          return (serveGen2 ? gen2Pages : gen1Pages)[request.pageIndex]!.object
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
      const inFlightPage1 = sessionA.browsePage(dirId, 1)
      await page1Started.promise

      // Evict dirId#0 so loadDirectory must fetch page 0 remotely and detect the conflicting G2.
      await sessionB.browsePage(otherDir, 0)
      serveGen2 = true
      await expect(client.loadDirectory(dirId)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)

      releaseGen1Page1.resolve()
      // The invalidated in-flight browse must not silently commit stale pages;
      // its retry sees the same conflicting G2 and fails protocol as well.
      await expect(inFlightPage1).rejects.toBeInstanceOf(CatalogClientError)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('surfaces persisted DirectoryFailureError instead of leaking a stale page when invalidated mid-flight', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x83)
    const otherDir = signedCatalogIdentity(0x8f)
    const gen1Pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x95), 3, { entrySeedBase: 0x20 })
    const otherPages = await buildPages(fixture, otherDir, signedCatalogIdentity(0x97), 1, { entrySeedBase: 0x70 })
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xa1),
      5_000n,
    )
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    let failPage0 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === otherDir[0]) return otherPages[0]!.object
          if (request.pageIndex === 0) {
            return failPage0 ? failureObject : gen1Pages[0]!.object
          }
          page1Started.resolve()
          await releasePage1.promise
          return gen1Pages[1]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      await sessionA.browsePage(dirId, 0)
      const inFlightPage1 = sessionA.browsePage(dirId, 1)
      await page1Started.promise

      await sessionB.browsePage(otherDir, 0)
      failPage0 = true
      await expect(client.loadDirectory(dirId)).rejects.toBeInstanceOf(DirectoryFailureError)

      releasePage1.resolve()
      await expect(inFlightPage1).rejects.toBeInstanceOf(DirectoryFailureError)
      expect(cachedPageIndicesViaSession(client, dirId, 3)).toEqual([])
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('queued and protocol-checked browse flight invalidation', () => {
  it('skips sending a redundant queued RPC and returns the committed page after admission wakeup', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x84)
    const holdDir = signedCatalogIdentity(0x85)
    const fairDir1 = signedCatalogIdentity(0x86)
    const fairDir2 = signedCatalogIdentity(0x8f)
    const gen1 = signedCatalogIdentity(0x96)
    const gen1Text = encodeBase64Url(gen1)
    const pages = await buildPages(fixture, dirId, gen1, 2, { entrySeedBase: 0x10 })
    const holdPages = await buildPages(fixture, holdDir, signedCatalogIdentity(0x98), 1, { entrySeedBase: 0x70 })
    const fairPages1 = await buildPages(fixture, fairDir1, signedCatalogIdentity(0x99), 1, { entrySeedBase: 0x80 })
    const fairPages2 = await buildPages(fixture, fairDir2, signedCatalogIdentity(0x9e), 1, { entrySeedBase: 0x90 })

    const holdStarted = deferred<void>()
    const releaseHold = deferred<void>()
    const fair1Started = deferred<void>()
    const releaseFair1 = deferred<void>()
    const fair2Started = deferred<void>()
    const releaseFair2 = deferred<void>()
    const dirRequests: number[] = []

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
          if (request.directoryId[0] === fairDir1[0]) {
            fair1Started.resolve()
            await releaseFair1.promise
            return fairPages1[0]!.object
          }
          if (request.directoryId[0] === fairDir2[0]) {
            fair2Started.resolve()
            await releaseFair2.promise
            return fairPages2[0]!.object
          }
          dirRequests.push(request.pageIndex)
          return pages[request.pageIndex]!.object
        },
      },
    })

    const fairSession1 = client.createBrowseSession()
    const fairSession2 = client.createBrowseSession()
    const queuedSession = client.createBrowseSession()
    try {
      // Seed page 0 and parked cursor@1 via findEntry without prefetching page 1.
      expect((await client.findEntry(dirId, 'file-0000.bin'))?.page.pageIndex).toBe(0)

      // Occupy the sole slot, then enqueue fairDir1 (interactive #0), fairDir2 (interactive #1),
      // dirId page 1 (interactive #2), and loadDirectory(dirId) (primary #0).
      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise

      const fairBrowse1 = fairSession1.browsePage(fairDir1, 0)
      const fairBrowse2 = fairSession2.browsePage(fairDir2, 0)
      const queuedPage1 = queuedSession.browsePage(dirId, 1)
      const queuedLoad = client.loadDirectory(dirId)

      // Fairness grants fairDir1 (1st interactive), then loadDirectory (fetches final page 1 and commits
      // while fairDir2 holds the sole slot) ahead of queuedPage1.
      releaseHold.resolve()
      await holdLoad
      await fair1Started.promise
      releaseFair1.resolve()
      await fairBrowse1

      const committed = await queuedLoad
      expect(committed.generationText).toBe(gen1Text)

      await fair2Started.promise
      releaseFair2.resolve()
      await fairBrowse2

      const page1 = await queuedPage1
      expect(page1.generationText).toBe(gen1Text)
      expect(page1.pageIndex).toBe(1)
      // Queued page-1 flight woke up invalidated after commit and never sent a duplicate page-1 RPC.
      expect(dirRequests).toEqual([0, 1])
    } finally {
      fairSession1.cancel()
      fairSession2.cancel()
      queuedSession.cancel()
      client.close()
      fixture.close()
    }
  })

  it('still invokes failProtocol when an invalidated in-flight browse response violates protocol invariants', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x87)
    const otherDir = signedCatalogIdentity(0x90)
    const gen1 = signedCatalogIdentity(0x9a)
    const gen1Page0 = await fixture.sealPage({
      directoryId: dirId,
      generation: gen1,
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: new Uint8Array(32),
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb1), name: 'alpha.txt' }],
    })
    const badGen1Page1 = await fixture.sealPage({
      directoryId: dirId,
      generation: gen1,
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: gen1Page0.commitment,
      omittedCount: 2n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb2), name: 'beta.txt' }],
    })
    const otherPages = await buildPages(fixture, otherDir, signedCatalogIdentity(0x9b), 1, { entrySeedBase: 0xc0 })
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb9),
      5_000n,
    )
    const page1Started = deferred<void>()
    const releaseBadPage1 = deferred<void>()
    const protocolFailures: unknown[] = []
    let failPage0 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === otherDir[0]) return otherPages[0]!.object
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releaseBadPage1.promise
            return badGen1Page1.object
          }
          return failPage0 ? failureObject : gen1Page0.object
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
      const inFlightPage1 = sessionA.browsePage(dirId, 1)
      await page1Started.promise

      // Evict dirId#0 and record a directory failure to bump dirId's epoch before badGen1Page1 arrives.
      await sessionB.browsePage(otherDir, 0)
      failPage0 = true
      await expect(client.loadDirectory(dirId)).rejects.toBeInstanceOf(DirectoryFailureError)

      releaseBadPage1.resolve()
      await expect(inFlightPage1).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('converges to the committed page when an invalidated in-flight browse receives a stale DirectoryFailureError', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x88)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x9c), 2, { entrySeedBase: 0xd0 })
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xa2),
      5_000n,
    )
    const pipelineStarted = deferred<void>()
    const releasePipeline = deferred<void>()
    const browseStarted = deferred<void>()
    const releaseBrowseFailure = deferred<void>()
    let page0Calls = 0
    const store = new MemoryCatalogPageStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) {
            page0Calls += 1
            if (page0Calls === 1) return pages[0]!.object
            browseStarted.resolve()
            await releaseBrowseFailure.promise
            return failureObject
          }
          pipelineStarted.resolve()
          await releasePipeline.promise
          return pages[1]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // loadDirectory stages page 0 and pauses on page 1; concurrent browsePage(0) launches a fresh page-0 RPC.
      const wideLoad = client.loadDirectory(dirId)
      await pipelineStarted.promise

      const inFlightBrowse0 = session.browsePage(dirId, 0)
      await browseStarted.promise

      // Commit the directory before browsePage(0)'s stale DirectoryFailureError settles.
      releasePipeline.resolve()
      const committed = await wideLoad
      expect(committed.pageCount).toBe(2)

      releaseBrowseFailure.resolve()
      const page0 = await inFlightBrowse0
      expect(page0.pageIndex).toBe(0)
      expect(page0.generationText).toBe(committed.generationText)
      expect(store.loadFailure(committed.directoryIdText)).toBeUndefined()
      expect(page0Calls).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('restarts a queued browse cleanly when failure is cleared before wakeup without a committed store entry', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x89)
    const evictDir = signedCatalogIdentity(0x80)
    const holdDir = signedCatalogIdentity(0x8a)
    const fairDir1 = signedCatalogIdentity(0x8b)
    const fairDir2 = signedCatalogIdentity(0x8c)
    const fairDir3 = signedCatalogIdentity(0x8d)
    const gen1 = signedCatalogIdentity(0x9d)
    const gen1Text = encodeBase64Url(gen1)
    const pages = await buildPages(fixture, dirId, gen1, 2, { entrySeedBase: 0x10 })
    const evictPages = await buildPages(fixture, evictDir, signedCatalogIdentity(0x90), 1, { entrySeedBase: 0x60 })
    const holdPages = await buildPages(fixture, holdDir, signedCatalogIdentity(0x9f), 1, { entrySeedBase: 0x70 })
    const fairPages1 = await buildPages(fixture, fairDir1, signedCatalogIdentity(0xa3), 1, { entrySeedBase: 0x80 })
    const fairPages2 = await buildPages(fixture, fairDir2, signedCatalogIdentity(0xa4), 1, { entrySeedBase: 0x90 })
    const fairPages3 = await buildPages(fixture, fairDir3, signedCatalogIdentity(0xa6), 1, { entrySeedBase: 0xa0 })
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xa5),
      500n,
    )

    const holdStarted = deferred<void>()
    const releaseHold = deferred<void>()
    const fair2Started = deferred<void>()
    const releaseFair2 = deferred<void>()
    const dirRequests: string[] = []
    let nowMs = 1_000
    let dirMode: 'ok' | 'fail' | 'transient-page1' = 'ok'

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 1,
      store: new MemoryCatalogPageStore(),
      // Single browse page slot lets evictDir evict dirId#0 while keeping dirId's parked cursor@1 intact.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      now: () => nowMs,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === evictDir[0]) return evictPages[0]!.object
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
          if (request.directoryId[0] === fairDir3[0]) return fairPages3[0]!.object
          dirRequests.push(`${dirMode}#${request.pageIndex}`)
          if (request.pageIndex === 0 && dirMode === 'fail') return failureObject
          if (request.pageIndex === 1 && dirMode === 'transient-page1') {
            dirMode = 'ok'
            throw new Error('transient page 1 hiccup')
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const evictSession = client.createBrowseSession()
    const fairSession1 = client.createBrowseSession()
    const fairSession2 = client.createBrowseSession()
    const fairSession3 = client.createBrowseSession()
    const queuedSession = client.createBrowseSession()
    try {
      // Seed page 0 and parked cursor@1 via findEntry without prefetching page 1.
      expect((await client.findEntry(dirId, 'file-0000.bin'))?.page.pageIndex).toBe(0)
      await evictSession.browsePage(evictDir, 0)

      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise

      // Queue order: interactive [fair1, fair2, fair3, queuedPage1], load [loadFail].
      dirMode = 'fail'
      const fair1 = fairSession1.browsePage(fairDir1, 0)
      const fair2 = fairSession2.browsePage(fairDir2, 0)
      const fair3 = fairSession3.browsePage(fairDir3, 0)
      const queuedPage1 = queuedSession.browsePage(dirId, 1)
      const loadFail = client.loadDirectory(dirId)

      // hold -> fair1 -> loadFail (fetches uncached page 0, bumps epoch & persists failure) -> fair2.
      releaseHold.resolve()
      await holdLoad
      await fair1
      await expect(loadFail).rejects.toBeInstanceOf(DirectoryFailureError)
      await fair2Started.promise

      // Enqueue a second load while fair2 runs; fair3 consumes the 1 interactive
      // grant so fairness runs loadClearFailure ahead of queuedPage1.
      nowMs = 2_000
      dirMode = 'transient-page1'
      const loadClearFailure = client.loadDirectory(dirId, { explicitRetry: true })

      releaseFair2.resolve()
      await fair2
      await fair3
      await expect(loadClearFailure).rejects.toThrow('transient page 1 hiccup')

      // queuedPage1 wakes with empty store and stale epoch once loadClearFailure clears the
      // cached failure on page 0; it skips its invalidated continuation RPC and restarts cleanly from page 0 to page 1.
      const page1 = await queuedPage1
      expect(page1.generationText).toBe(gen1Text)
      expect(page1.pageIndex).toBe(1)
      expect(dirRequests).toEqual(['ok#0', 'fail#0', 'transient-page1#0', 'transient-page1#0', 'transient-page1#1', 'ok#1'])
    } finally {
      evictSession.cancel()
      fairSession1.cancel()
      fairSession2.cancel()
      fairSession3.cancel()
      queuedSession.cancel()
      client.close()
      fixture.close()
    }
  })
})
