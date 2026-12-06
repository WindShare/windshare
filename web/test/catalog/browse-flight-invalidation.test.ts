import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  DirectoryFailureError,
} from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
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

function requestGenTag(
  generation: Uint8Array | undefined,
  serveGen2: boolean,
  gen2Text: string,
): 'g1' | 'g2' {
  if (generation === undefined) return serveGen2 ? 'g2' : 'g1'
  return encodeBase64Url(generation) === gen2Text ? 'g2' : 'g1'
}

describe('in-flight browse epoch invalidation convergence', () => {
  it('returns the newly committed generation page in 0 extra RPCs when loadDirectory supersedes an adopted in-flight browse', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x81)
    const gen1 = signedCatalogIdentity(0x91)
    const gen2 = signedCatalogIdentity(0x92)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const prefetchStarted = deferred<void>()
    const releaseGen1Page1 = deferred<void>()
    const fetched: string[] = []
    let serveGen2 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          const genTag = requestGenTag(request.generation, serveGen2, gen2Text)
          fetched.push(`${genTag}#${request.pageIndex}`)
          if (genTag === 'g1' && request.pageIndex === 1) {
            prefetchStarted.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          return (genTag === 'g2' ? gen2Pages : gen1Pages)[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const prefetch = client.prefetchPage(dirId, 1)
      await prefetchStarted.promise

      // Primary browse adopts the in-flight G1 page-1 prefetch.
      const adoptedBrowse = client.browsePage(dirId, 1)

      // loadDirectory commits G2 while the G1 page-1 flight is still in flight.
      serveGen2 = true
      const committed = await client.loadDirectory(dirId, { explicitRetry: true })
      expect(committed.generationText).toBe(gen2Text)

      releaseGen1Page1.resolve()
      const page1 = await adoptedBrowse
      await prefetch

      // Caller receives committed G2 page 1 with zero extra RPCs after commit.
      expect(page1.generationText).toBe(gen2Text)
      expect(page1.pageIndex).toBe(1)
      expect(fetched).toEqual(['g1#0', 'g1#1', 'g2#0', 'g2#1', 'g2#2'])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('rejects with RangeError when a committed new generation shrinks below the in-flight target page', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x82)
    const gen1 = signedCatalogIdentity(0x93)
    const gen2 = signedCatalogIdentity(0x94)
    const gen1Pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildPages(fixture, dirId, gen2, 1, { entrySeedBase: 0x50 })
    const page1Started = deferred<void>()
    const releaseGen1Page1 = deferred<void>()
    let serveGen2 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releaseGen1Page1.promise
            return gen1Pages[1]!.object
          }
          return (serveGen2 ? gen2Pages : gen1Pages)[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const inFlightPage1 = client.browsePage(dirId, 1)
      await page1Started.promise

      serveGen2 = true
      const committed = await client.loadDirectory(dirId, { explicitRetry: true })
      expect(committed.pageCount).toBe(1)

      releaseGen1Page1.resolve()
      await expect(inFlightPage1).rejects.toBeInstanceOf(RangeError)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('surfaces persisted DirectoryFailureError instead of leaking a stale page when invalidated mid-flight', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x83)
    const gen1Pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x95), 3, { entrySeedBase: 0x20 })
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
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) {
            return failPage0 ? failureObject : gen1Pages[0]!.object
          }
          page1Started.resolve()
          await releasePage1.promise
          return gen1Pages[1]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const inFlightPage1 = client.browsePage(dirId, 1)
      await page1Started.promise

      failPage0 = true
      await expect(client.loadDirectory(dirId, { explicitRetry: true })).rejects.toBeInstanceOf(DirectoryFailureError)

      releasePage1.resolve()
      await expect(inFlightPage1).rejects.toBeInstanceOf(DirectoryFailureError)
      expect(client.peekCachedPages(dirId)).toEqual([])
    } finally {
      client.close()
      fixture.close()
    }
  })
})

describe('queued and protocol-checked browse flight invalidation', () => {
  it('skips sending a stale queued RPC and returns the committed generation page after admission wakeup', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x84)
    const holdDir = signedCatalogIdentity(0x85)
    const fairDir = signedCatalogIdentity(0x86)
    const gen1 = signedCatalogIdentity(0x96)
    const gen2 = signedCatalogIdentity(0x97)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildPages(fixture, dirId, gen1, 3, { entrySeedBase: 0x10 })
    const gen2Pages = await buildPages(fixture, dirId, gen2, 3, { entrySeedBase: 0x40 })
    const holdPages = await buildPages(fixture, holdDir, signedCatalogIdentity(0x98), 1, { entrySeedBase: 0x70 })
    const fairPages = await buildPages(fixture, fairDir, signedCatalogIdentity(0x99), 1, { entrySeedBase: 0x80 })

    const holdStarted = deferred<void>()
    const releaseHold = deferred<void>()
    const fairStarted = deferred<void>()
    const releaseFair = deferred<void>()
    const dirRequests: string[] = []
    let serveGen2 = false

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
          if (request.directoryId[0] === fairDir[0]) {
            fairStarted.resolve()
            await releaseFair.promise
            return fairPages[0]!.object
          }
          const genTag = requestGenTag(request.generation, serveGen2, gen2Text)
          dirRequests.push(`${genTag}#${request.pageIndex}`)
          return (genTag === 'g2' ? gen2Pages : gen1Pages)[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)

      // Occupy the sole slot, then enqueue fairDir (interactive #0), dirId page 1
      // (interactive #1 pinned to G1), and loadDirectory(dirId) (load #0).
      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise

      serveGen2 = true
      const fairBrowse = client.browsePage(fairDir, 0)
      const queuedPage1 = client.browsePage(dirId, 1)
      const queuedLoadG2 = client.loadDirectory(dirId, { explicitRetry: true })

      // Fairness grants fairDir (1st interactive) then loadDirectory(G2) ahead of queuedPage1.
      releaseHold.resolve()
      await holdLoad
      await fairStarted.promise
      releaseFair.resolve()
      await fairBrowse

      const committed = await queuedLoadG2
      expect(committed.generationText).toBe(gen2Text)

      const page1 = await queuedPage1
      expect(page1.generationText).toBe(gen2Text)
      expect(page1.pageIndex).toBe(1)
      // Queued G1 page-1 flight woke up invalidated and never sent a stale g1#1 RPC.
      expect(dirRequests).toEqual(['g1#0', 'g2#0', 'g2#1', 'g2#2'])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('still invokes failProtocol when an invalidated in-flight browse response violates protocol invariants', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x87)
    const gen1 = signedCatalogIdentity(0x9a)
    const gen2 = signedCatalogIdentity(0x9b)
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
    const gen2Pages = await buildPages(fixture, dirId, gen2, 2, { entrySeedBase: 0xc0 })
    const page1Started = deferred<void>()
    const releaseBadPage1 = deferred<void>()
    const protocolFailures: unknown[] = []
    let serveGen2 = false

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 1 && !serveGen2) {
            page1Started.resolve()
            await releaseBadPage1.promise
            return badGen1Page1.object
          }
          if (serveGen2) return gen2Pages[request.pageIndex]!.object
          return gen1Page0.object
        },
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)
      const inFlightPage1 = client.browsePage(dirId, 1)
      await page1Started.promise

      serveGen2 = true
      await client.loadDirectory(dirId, { explicitRetry: true })

      releaseBadPage1.resolve()
      await expect(inFlightPage1).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogClientError)
    } finally {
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
            if (page0Calls === 1) {
              browseStarted.resolve()
              await releaseBrowseFailure.promise
              return failureObject
            }
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      const inFlightBrowse0 = client.browsePage(dirId, 0)
      await browseStarted.promise

      const committed = await client.loadDirectory(dirId)
      expect(committed.pageCount).toBe(2)

      releaseBrowseFailure.resolve()
      const page0 = await inFlightBrowse0
      expect(page0.pageIndex).toBe(0)
      expect(page0.generationText).toBe(committed.generationText)
      expect(store.loadFailure(committed.directoryIdText)).toBeUndefined()
      expect(page0Calls).toBe(2)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('restarts a queued browse on the new generation when failure is cleared before wakeup without a committed store entry', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x89)
    const holdDir = signedCatalogIdentity(0x8a)
    const fairDir1 = signedCatalogIdentity(0x8b)
    const fairDir2 = signedCatalogIdentity(0x8c)
    const fairDir3 = signedCatalogIdentity(0x8d)
    const gen1 = signedCatalogIdentity(0x9d)
    const gen2 = signedCatalogIdentity(0x9e)
    const gen1Text = encodeBase64Url(gen1)
    const gen2Text = encodeBase64Url(gen2)
    const gen1Pages = await buildPages(fixture, dirId, gen1, 2, { entrySeedBase: 0x10 })
    const gen2Pages = await buildPages(fixture, dirId, gen2, 2, { entrySeedBase: 0x40 })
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
    let dirMode: 'g1' | 'fail' | 'g2-transient-page1' | 'g2' = 'g1'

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
          if (request.directoryId[0] === fairDir3[0]) return fairPages3[0]!.object
          if (request.generation !== undefined) {
            const genTag = encodeBase64Url(request.generation) === gen1Text ? 'g1' : 'g2'
            dirRequests.push(`${genTag}#${request.pageIndex}`)
            if (dirMode === 'g2-transient-page1' && request.pageIndex === 1) {
              dirMode = 'g2'
              throw new Error('transient page 1 hiccup')
            }
            return (genTag === 'g2' ? gen2Pages : gen1Pages)[request.pageIndex]!.object
          }
          dirRequests.push(`${dirMode}#0`)
          if (dirMode === 'fail') return failureObject
          return (dirMode === 'g1' ? gen1Pages : gen2Pages)[0]!.object
        },
      },
    })

    try {
      await client.browsePage(dirId, 0)

      const holdLoad = client.loadDirectory(holdDir)
      await holdStarted.promise

      // Queue order: interactive [fair1, fair2, fair3, queuedPage1(G1)], load [loadFail].
      dirMode = 'fail'
      const fair1 = client.browsePage(fairDir1, 0)
      const fair2 = client.browsePage(fairDir2, 0)
      const fair3 = client.browsePage(fairDir3, 0)
      const queuedPage1 = client.browsePage(dirId, 1)
      const loadFail = client.loadDirectory(dirId, { explicitRetry: true })

      // hold -> fair1 -> loadFail (bumps epoch & persists failure) -> fair2.
      releaseHold.resolve()
      await holdLoad
      await fair1
      await expect(loadFail).rejects.toBeInstanceOf(DirectoryFailureError)
      await fair2Started.promise

      // Enqueue a second load while fair2 runs; fair3 consumes the 1 interactive
      // grant so fairness runs loadClearFailure ahead of queuedPage1.
      nowMs = 2_000
      dirMode = 'g2-transient-page1'
      const loadClearFailure = client.loadDirectory(dirId, { explicitRetry: true })

      releaseFair2.resolve()
      await fair2
      await fair3
      await expect(loadClearFailure).rejects.toThrow('transient page 1 hiccup')

      // queuedPage1 wakes with empty store and stale epoch; it must skip g1#1 and fetch G2.
      const page1 = await queuedPage1
      expect(page1.generationText).toBe(gen2Text)
      expect(page1.pageIndex).toBe(1)
      expect(dirRequests).not.toContain('g1#1')
      expect(dirRequests).toEqual(['g1#0', 'fail#0', 'g2-transient-page1#0', 'g2#1', 'g2#0', 'g2#1'])
    } finally {
      client.close()
      fixture.close()
    }
  })
})
