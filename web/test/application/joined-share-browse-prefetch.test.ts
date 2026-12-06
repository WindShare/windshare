import { describe, expect, it, vi } from 'vitest'

import {
  JoinedBrowserShare,
  type BrowseDirectory,
} from '../../src/application/browser-share/gateway'
import { CatalogClient } from '../../src/catalog/client'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import {
  cachedPageIndicesViaSession,
  createSignedCatalogFixture,
  peekCachedPageViaSession,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from '../catalog/signed-catalog-fixture'

interface Deferred<T> {
  readonly promise: Promise<T>
  readonly resolve: (value: T) => void
  readonly reject: (reason?: unknown) => void
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

async function sealDirectoryPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  seedBase: number,
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount: 0n,
      entries: [
        {
          kind: 'file',
          id: signedCatalogIdentity(seedBase + pageIndex),
          name: `item-${String(pageIndex).padStart(2, '0')}.bin`,
          expectedSize: BigInt((pageIndex + 1) * 100),
        },
      ],
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

function makeJoinedShare(
  fixture: SignedCatalogFixture,
  catalog: CatalogClient,
): JoinedBrowserShare {
  return new JoinedBrowserShare({
    descriptor: fixture.descriptor,
    supervisor: { close: async () => undefined } as never,
    catalog,
    recoveryIdentity: 'joined-prefetch-test',
  })
}

function makeBrowseDirectory(id: Uint8Array<ArrayBuffer>, path: readonly string[], ancestry: readonly string[]): BrowseDirectory {
  return Object.freeze({
    id,
    idText: encodeBase64Url(id),
    path: Object.freeze([...path]),
    ancestry: Object.freeze([...ancestry]),
  })
}

describe('JoinedBrowserShare browse session prefetch and unified cache facade', () => {
  it('prefetches page 1 on interactive session render, seamlessly adopts it on flip or skip, and isolates stateless page reads', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const otherId = signedCatalogIdentity(0x90)
    const rootPages = await sealDirectoryPages(fixture, rootId, signedCatalogIdentity(0x41), 4, 0x10)
    const otherPages = await sealDirectoryPages(fixture, otherId, signedCatalogIdentity(0x42), 2, 0x30)

    const fetched: string[] = []
    const abortedSignals: string[] = []
    const page1Started = deferred<void>()
    const releasePage1 = deferred<void>()
    const page2Started = deferred<void>()
    const releasePage2 = deferred<void>()
    const page3Started = deferred<void>()
    const releasePage3 = deferred<void>()

    // Omit `store` to verify CatalogClient owns its default in-memory store cleanly.
    const catalog = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          const isOther = request.directoryId[0] === otherId[0]
          const label = `${isOther ? 'other' : 'root'}#${request.pageIndex}`
          fetched.push(label)
          signal.addEventListener('abort', () => abortedSignals.push(label), { once: true })
          if (isOther) {
            return otherPages[request.pageIndex]!.object
          }
          if (request.pageIndex === 1) {
            page1Started.resolve()
            await releasePage1.promise
          } else if (request.pageIndex === 2) {
            page2Started.resolve()
            await releasePage2.promise
          } else if (request.pageIndex === 3) {
            page3Started.resolve()
            await releasePage3.promise
          }
          signal.throwIfAborted()
          return rootPages[request.pageIndex]!.object
        },
      },
    })
    const joined = makeJoinedShare(fixture, catalog)
    const session = joined.createBrowseSession()
    const root = joined.rootDirectory()
    const other = makeBrowseDirectory(otherId, ['Other'], [root.idText, encodeBase64Url(otherId)])

    try {
      // Opening page 0 through a BrowseSession schedules page 1 in the background.
      const page0 = await session.page(root, 0)
      expect(page0.pageIndex).toBe(0)
      await page1Started.promise
      expect(fetched).toEqual(['root#0', 'root#1'])
      expect(abortedSignals).toEqual([])

      // Stateless JoinedBrowserShare.findEntry lookups (e.g. source replacement) never cancel interactive session prefetch.
      const nonInteractiveOther = await joined.findEntry(other, 'item-00.bin')
      expect(nonInteractiveOther?.page.pageIndex).toBe(0)
      expect(nonInteractiveOther?.entry.name).toBe('item-00.bin')
      expect(abortedSignals).toEqual([])

      // Clicking page 1 adopts the in-flight prefetch without re-fetching or aborting it.
      const flipToPage1 = session.page(root, 1)
      expect(abortedSignals).toEqual([])
      releasePage1.resolve()
      const page1 = await flipToPage1
      expect(page1.pageIndex).toBe(1)
      await page2Started.promise
      expect(fetched).toEqual(['root#0', 'root#1', 'other#0', 'root#2'])
      expect(abortedSignals).toEqual([])

      // Jumping directly to page 3 while page 2 is prefetching adopts root#2 as step 1 without refetching it.
      const jumpToPage3 = session.page(root, 3)
      expect(abortedSignals).toEqual([])
      releasePage2.resolve()
      await page3Started.promise
      releasePage3.resolve()
      const page3 = await jumpToPage3
      expect(page3.pageIndex).toBe(3)
      expect(fetched).toEqual(['root#0', 'root#1', 'other#0', 'root#2', 'root#3'])

      // Returning to cached page 0 hits peekCachedPage synchronously and re-prefetches nothing beyond page 1 (already cached).
      expect(session.peekCachedPage(root, 0)?.pageIndex).toBe(0)
      await session.page(root, 0)
      expect(fetched).toEqual(['root#0', 'root#1', 'other#0', 'root#2', 'root#3'])
    } finally {
      session.cancel()
      await joined.close()
      fixture.close()
    }
  })

  it('aborts an unrelated in-flight prefetch synchronously on leaving, session cancel, or explicitRetry', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const otherId = signedCatalogIdentity(0x91)
    const rootPages = await sealDirectoryPages(fixture, rootId, signedCatalogIdentity(0x43), 3, 0x50)
    const otherPages = await sealDirectoryPages(fixture, otherId, signedCatalogIdentity(0x44), 2, 0x60)

    const aborted: string[] = []
    let rootPage1Attempts = 0
    const firstPage1Started = deferred<void>()
    const rootPage2Started = deferred<void>()
    const otherPage1Started = deferred<void>()
    const neverResolve = deferred<void>()
    const secondPage1Started = deferred<void>()
    const releaseSecondPage1 = deferred<void>()

    const catalog = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          const isOther = request.directoryId[0] === otherId[0]
          const label = `${isOther ? 'other' : 'root'}#${request.pageIndex}`
          signal.addEventListener('abort', () => aborted.push(label), { once: true })
          if (isOther) {
            if (request.pageIndex === 1) {
              otherPage1Started.resolve()
              await neverResolve.promise
            }
            return otherPages[request.pageIndex]!.object
          }
          if (request.pageIndex === 1) {
            rootPage1Attempts += 1
            if (rootPage1Attempts === 1) {
              firstPage1Started.resolve()
              await neverResolve.promise
            }
            secondPage1Started.resolve()
            await releaseSecondPage1.promise
          } else if (request.pageIndex === 2) {
            rootPage2Started.resolve()
            await neverResolve.promise
          }
          signal.throwIfAborted()
          return rootPages[request.pageIndex]!.object
        },
      },
    })
    const joined = makeJoinedShare(fixture, catalog)
    const session = joined.createBrowseSession()
    const root = joined.rootDirectory()
    const other = makeBrowseDirectory(otherId, ['Other'], [root.idText, encodeBase64Url(otherId)])

    try {
      await session.page(root, 0)
      await firstPage1Started.promise

      // Explicit retry aborts the prior prefetch synchronously before starting a clean RPC.
      const retryPage1 = session.page(root, 1, { explicitRetry: true })
      expect(aborted).toEqual(['root#1'])
      await secondPage1Started.promise
      releaseSecondPage1.resolve()
      const page1 = await retryPage1
      expect(page1.pageIndex).toBe(1)
      expect(rootPage1Attempts).toBe(2)

      // Leaving to another directory aborts root#2 prefetch synchronously, and session.cancel aborts other#1.
      await rootPage2Started.promise
      const openOther = session.page(other, 0)
      expect(aborted).toEqual(['root#1', 'root#2'])
      await openOther
      await otherPage1Started.promise

      session.cancel(new DOMException('Suspended for replacement join', 'AbortError'))
      expect(aborted).toEqual(['root#1', 'root#2', 'other#1'])
    } finally {
      session.cancel()
      await joined.close()
      fixture.close()
    }
  })

  it('serves committed directory pages through cached-first scanDirectory so selection shape probing takes 0 browsePage calls', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootPages = await sealDirectoryPages(fixture, rootId, signedCatalogIdentity(0x45), 4, 0x70)

    let networkFetches = 0
    const catalog = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request) => {
          networkFetches += 1
          return rootPages[request.pageIndex]!.object
        },
      },
    })

    try {
      const committed = await catalog.loadDirectory(rootId)
      expect(committed.pageCount).toBe(4)
      expect(cachedPageIndicesViaSession(catalog, rootId, 4)).toEqual([0, 1, 2, 3])

      const lastPage = peekCachedPageViaSession(catalog, rootId, 3)!
      const targetEntry = lastPage.entries[0]!
      const policy = new SelectionPolicy(false)
      policy.set(targetEntry, [fixture.descriptor.syntheticRootId], true)

      networkFetches = 0
      const browseSpy = vi.spyOn(catalog, 'browsePage')
      const shape = await inspectSelectionShape(
        fixture.descriptor,
        catalog,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(shape).toEqual({
        kind: 'single-file',
        file: targetEntry,
        sourcePath: ['item-03.bin'],
        exactBytes: 400n,
      })
      expect(networkFetches).toBe(0)
      expect(browseSpy).not.toHaveBeenCalled()
    } finally {
      catalog.close()
      fixture.close()
    }
  })
})
