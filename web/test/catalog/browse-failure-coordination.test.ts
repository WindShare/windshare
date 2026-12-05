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
  readonly onStoreFailure?: () => Promise<void> | undefined
  readonly onClearFailure?: (directoryIdText: string) => Promise<void> | undefined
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
    begin: (id) => inner.begin(id),
    stage: (page) => inner.stage(page),
    commit: (dir) => inner.commit(dir),
    storeFailure: async (cached) => {
      counts.stores += 1
      await options.onStoreFailure?.()
      return inner.storeFailure(cached)
    },
    clearFailure: (id) => {
      counts.clears += 1
      return options.onClearFailure?.(id) ?? inner.clearFailure(id)
    },
    abort: (id) => inner.abort(id),
    close: () => inner.close(),
  }
  return { inner, store, counts }
}

describe('catalog failure-store and browse-cache state coordination', () => {
  it('clears a failure written during an in-flight browsePage(0) across shared-store clients without split-brain', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0x71)
    const dirIdText = encodeBase64Url(dirId)
    const pages = await buildPages(fixture, dirId, signedCatalogIdentity(0x81), 3)
    const failureObject = encodeRetryableFailure(
      fixture.descriptor.shareInstance,
      dirId,
      signedCatalogIdentity(0xb1),
      5_000n,
    )
    const browseStarted = deferred<void>()
    const releaseBrowse = deferred<void>()
    const { store, counts } = observeStore()

    const browseClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      storageIdentity: 'shared-store-authority',
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) {
            browseStarted.resolve()
            await releaseBrowse.promise
          }
          return pages[request.pageIndex]!.object
        },
      },
    })
    const failingLoadClient = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      storageIdentity: 'shared-store-authority',
      now: () => 1_000,
      operations: {
        fetchPage: async () => failureObject,
      },
    })

    try {
      // browseClient starts browsePage(0) while store has no failure.
      const browseTask = browseClient.browsePage(dirId, 0)
      await browseStarted.promise

      // Sibling client sharing the same store persists a retryable failure for dirId.
      await expect(failingLoadClient.loadDirectory(dirId)).rejects.toBeInstanceOf(DirectoryFailureError)
      await expect(store.loadFailure(dirIdText)).resolves.toBeDefined()

      // browseClient's in-flight page 0 clears the superseded failure before caching page 0.
      releaseBrowse.resolve()
      const page0 = await browseTask
      expect(page0.pageIndex).toBe(0)
      expect(counts.clears).toBe(1)
      await expect(store.loadFailure(dirIdText)).resolves.toBeUndefined()

      // Subsequent pagination and full load proceed without being blocked by the stale failure.
      const page1 = await browseClient.browsePage(dirId, 1)
      expect(page1.pageIndex).toBe(1)
      const committed = await browseClient.loadDirectory(dirId)
      expect(committed.pageCount).toBe(3)
    } finally {
      browseClient.close()
      failingLoadClient.close()
      fixture.close()
    }
  })

  it('serializes async storeFailure against a freshly started browsePage(0) inside the directory state lock', async () => {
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
    const storeFailurePaused = deferred<void>()
    const releaseStoreFailure = deferred<void>()
    let page0Calls = 0
    const { store, counts } = observeStore({
      onStoreFailure: async () => {
        storeFailurePaused.resolve()
        await releaseStoreFailure.promise
      },
    })

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store,
      now: () => 1_000,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) {
            page0Calls += 1
            return page0Calls === 1 ? failureObject : pages[0]!.object
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    try {
      // loadDirectory fails, invalidates browse cache, and suspends inside async storeFailure.
      const failingLoad = client.loadDirectory(dirId)
      await storeFailurePaused.promise

      // A freshly started browsePage(0) arrives while storeFailure is still pending:
      // loadFailure is still undefined, so its RPC succeeds and queues behind the state lock.
      const freshBrowse = client.browsePage(dirId, 0)
      for (let turn = 0; turn < 6; turn += 1) await Promise.resolve()

      // Once storeFailure commits, freshBrowse enters the state lock, clears the failure, and caches page 0.
      releaseStoreFailure.resolve()
      await expect(failingLoad).rejects.toBeInstanceOf(DirectoryFailureError)
      const page0 = await freshBrowse
      expect(page0.pageIndex).toBe(0)
      expect(counts.stores).toBe(1)
      expect(counts.clears).toBe(1)
      await expect(store.loadFailure(dirIdText)).resolves.toBeUndefined()
      expect(client.peekCachedBrowsePage(dirId, 0)?.pageIndex).toBe(0)

      const page1 = await client.browsePage(dirId, 1)
      expect(page1.pageIndex).toBe(1)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('completes browsePage(0) in 1 RTT without waiting on an active multi-page loadDirectory store lock', async () => {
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

    try {
      // loadDirectory holds withDirectoryStoreLock across its entire multi-page pipeline.
      const wideLoad = client.loadDirectory(dirId)
      await pipelineStarted.promise

      // Opening the same directory via browsePage(0) must resolve immediately without waiting
      // on wideLoad and without performing an unnecessary clearFailure store write.
      const page0 = await client.browsePage(dirId, 0)
      expect(page0.pageIndex).toBe(0)
      expect(counts.clears).toBe(0)

      releasePipeline.resolve()
      const committed = await wideLoad
      expect(committed.pageCount).toBe(4)
    } finally {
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
      onClearFailure: (id) => (
        failClearForErrDir && id === dirErrText
          ? Promise.reject(new CatalogPageStoreError('local-storage', 'clearFailure disk fault'))
          : undefined
      ),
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

    try {
      // Part 1: Failure written to the backing store while page 1 is in flight is cleared on page 1 publish.
      await client.browsePage(dirCont, 0)
      const page1Task = client.browsePage(dirCont, 1)
      await page1Started.promise
      await inner.storeFailure({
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
      await expect(store.loadFailure(dirContText)).resolves.toBeUndefined()

      // Part 2: If clearFailure throws a storage fault, page 0 is NOT cached in CatalogBrowseCache.
      await expect(client.browsePage(dirErr, 0)).rejects.toBeInstanceOf(DirectoryFailureError)
      nowMs = 2_000
      failErrDir = false
      failClearForErrDir = true
      await expect(client.browsePage(dirErr, 0, { explicitRetry: true })).rejects.toMatchObject({
        kind: 'local-storage',
        message: 'clearFailure disk fault',
      })
      expect(client.peekCachedBrowsePage(dirErr, 0)).toBeUndefined()
      await expect(store.loadFailure(dirErrText)).resolves.toBeDefined()
    } finally {
      client.close()
      fixture.close()
    }
  })
})
