import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'

import { CatalogClient, DirectoryFailureError } from '../../src/catalog/client'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
  type CatalogPageStore,
} from '../../src/catalog/page-store'
import { encodeBase64Url } from '../../src/crypto/bytes'
import {
  cachedPageIndicesViaSession,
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
  entrySeedBase = 0x20,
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

function observeStore(options: {
  readonly inner?: MemoryCatalogPageStore
  readonly onClearFailure?: (directoryIdText: string) => void
} = {}): {
  readonly inner: MemoryCatalogPageStore
  readonly store: CatalogPageStore
  readonly counts: { clears: number; stores: number }
} {
  const inner = options.inner ?? new MemoryCatalogPageStore()
  const counts = { clears: 0, stores: 0 }
  const store: CatalogPageStore = {
    loadDirectory: (id) => inner.loadDirectory(id),
    loadFailure: (id) => inner.loadFailure(id),
    loadPage: (dir, idx) => inner.loadPage(dir, idx),
    nodeOwner: (id) => inner.nodeOwner(id),
    begin: (id) => inner.begin(id),
    storeFailure: (cached) => {
      counts.stores += 1
      inner.storeFailure(cached)
    },
    clearFailure: (id) => {
      counts.clears += 1
      options.onClearFailure?.(id)
      inner.clearFailure(id)
    },
    close: () => inner.close(),
  }
  return { inner, store, counts }
}

describe('catalog failure-store and browse-cache state coordination', () => {
  it('completes browsePage(0) in 1 RTT without blocking on an active multi-page loadDirectory', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x73)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x83), 4)
    const pipelineStarted = deferred<void>()
    const releasePipeline = deferred<void>()
    const { store, counts } = observeStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 1) {
            pipelineStarted.resolve()
            await releasePipeline.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      const wideLoad = client.loadDirectory(dirId)
      await pipelineStarted.promise

      // Opening the same directory via browsePage(0) resolves immediately without waiting
      // on wideLoad and without performing an unnecessary clearFailure write.
      const page0 = await session.browsePage(dirId, 0)
      expect(page0.pageIndex).toBe(0)
      expect(counts.clears).toBe(0)

      releasePipeline.resolve()
      const committed = await wideLoad
      expect(committed.pageCount).toBe(4)

      // Revisiting the committed directory hits BrowseSession.peekCachedPage synchronously.
      expect(cachedPageIndicesViaSession(client, dirId, 4)).toEqual([0, 1, 2, 3])
      expect(peekCachedPageViaSession(client, dirId, 0)?.pageIndex).toBe(0)
      expect(peekCachedPageViaSession(client, dirId, 3)?.pageIndex).toBe(3)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('preserves cached failure across aborted explicit-retry loadDirectory and clears only after verified page 0', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x71)
    const dirIdText = encodeBase64Url(dirId)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x81), 3)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb1),
      500n,
    )
    let nowMs = 1_000
    let phase: 'fail' | 'abort' | 'succeed' = 'fail'
    const abortFetchStarted = deferred<void>()
    const { store, counts } = observeStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => nowMs,
      operations: {
        fetchPage: async (request, signal) => {
          if (phase === 'fail') return failureObject
          if (phase === 'abort') {
            abortFetchStarted.resolve()
            return await new Promise<Uint8Array>((_resolve, reject) => {
              signal.addEventListener('abort', () => {
                reject(signal.reason ?? new DOMException('aborted', 'AbortError'))
              }, { once: true })
            })
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await expect(client.loadDirectory(dirId)).rejects.toBeInstanceOf(DirectoryFailureError)
      expect(store.loadFailure(dirIdText)).toBeDefined()

      // After backoff, an explicit retry cancelled before page 0 arrives must NOT clear the failure.
      nowMs = 2_000
      phase = 'abort'
      const abortController = new AbortController()
      const cancelledRetry = client.loadDirectory(dirId, {
        explicitRetry: true,
        signal: abortController.signal,
      })
      await abortFetchStarted.promise
      abortController.abort(new DOMException('user cancelled', 'AbortError'))
      await expect(cancelledRetry).rejects.toMatchObject({ name: 'AbortError' })
      expect(counts.clears).toBe(0)
      expect(store.loadFailure(dirIdText)).toBeDefined()

      // Non-explicit browse is still blocked by the preserved failure.
      await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)

      // Once an explicit retry verifies page 0, the failure clears and the directory commits.
      phase = 'succeed'
      const committed = await client.loadDirectory(dirId, { explicitRetry: true })
      expect(committed.pageCount).toBe(3)
      expect(counts.clears).toBe(1)
      expect(store.loadFailure(dirIdText)).toBeUndefined()
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps active loadDirectory staging intact when a concurrent browsePage(0) observes a DirectoryFailureError', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x72)
    const dirIdText = encodeBase64Url(dirId)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x82), 3)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb2),
      5_000n,
    )
    const pipelineStarted = deferred<void>()
    const releasePipeline = deferred<void>()
    let page0Calls = 0
    const { store, counts } = observeStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) {
            page0Calls += 1
            return page0Calls === 1 ? pages[0]!.object : failureObject
          }
          if (request.pageIndex === 1) {
            pipelineStarted.resolve()
            await releasePipeline.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // loadDirectory stages page 0 and suspends in pipeline on page 1.
      const wideLoad = client.loadDirectory(dirId)
      await pipelineStarted.promise

      // Concurrent browsePage(0) receives a transient DirectoryFailureError and persists it
      // without clobbering wideLoad's in-progress staging transaction.
      await expect(session.browsePage(dirId, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      expect(counts.stores).toBe(1)
      expect(store.loadFailure(dirIdText)).toBeDefined()

      // wideLoad finishes staging pages 1..2, commits cleanly, and atomically clears the failure.
      releasePipeline.resolve()
      const committed = await wideLoad
      expect(committed.pageCount).toBe(3)
      expect(store.loadFailure(dirIdText)).toBeUndefined()
      expect(peekCachedPageViaSession(client, dirId, 0)?.pageIndex).toBe(0)
      expect(peekCachedPageViaSession(client, dirId, 2)?.pageIndex).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('clears superseded failures on continuation pages and preserves store/cache atomicity on clearFailure faults', async () => {
    const fixture = createSignedCatalogFixture()
    const dirCont = signedCatalogIdentity(0x74)
    const dirContText = encodeBase64Url(dirCont)
    const pagesCont = await buildPages(fixture, dirCont, signedCatalogIdentity(0x84), 3, 0x10)
    const dirErr = signedCatalogIdentity(0x75)
    const dirErrText = encodeBase64Url(dirErr)
    const pagesErr = await buildPages(fixture, dirErr, signedCatalogIdentity(0x85), 2, 0x40)
    const failureErr = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirErr,
      signedCatalogIdentity(0xb5),
      500n,
    )
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    let nowMs = 1_000
    let failErrDir = true
    let failClearForErrDir = false
    const { inner, store } = observeStore({
      onClearFailure: (id) => {
        if (failClearForErrDir && id === dirErrText) {
          throw new CatalogPageStoreError('local-storage', 'clearFailure fault')
        }
      },
    })

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => nowMs,
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === dirErr[0]) {
            return failErrDir ? failureErr : pagesErr[request.pageIndex]!.object
          }
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
          }
          return pagesCont[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Part 1: Failure recorded in the store while page 1 is in flight is cleared on page 1 publish.
      await session.browsePage(dirCont, 0)
      const page1Task = session.browsePage(dirCont, 1)
      await page1Started.promise
      inner.storeFailure({
        failure: {
          shareInstance: fixture.descriptor.shareInstance.slice(),
          directoryId: dirCont.slice(),
          directoryIdText: dirContText,
          attemptId: signedCatalogIdentity(0xb4),
          attemptIdText: encodeBase64Url(signedCatalogIdentity(0xb4)),
          code: 0x2007,
          kind: 'retryable',
          retryable: true,
          retryAfterMilliseconds: 5_000,
        },
        retryAtMilliseconds: 6_000,
      })
      releasePage1.resolve()
      const page1 = await page1Task
      expect(page1.pageIndex).toBe(1)
      expect(store.loadFailure(dirContText)).toBeUndefined()

      // Part 2: If clearFailure throws a storage fault, page 0 is NOT cached in CatalogBrowseCache.
      await expect(session.browsePage(dirErr, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      nowMs = 2_000
      failErrDir = false
      failClearForErrDir = true
      await expect(session.browsePage(dirErr, 0, { explicitRetry: true })).rejects.toMatchObject({
        kind: 'local-storage',
        message: 'clearFailure fault',
      })
      expect(peekCachedPageViaSession(client, dirErr, 0)).toBeUndefined()
      expect(store.loadFailure(dirErrText)).toBeDefined()
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})
