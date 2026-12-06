import { describe, expect, it } from 'vitest'

import { CatalogClient } from '../../src/catalog/client'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from './signed-catalog-fixture'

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
          name: `entry-${String(pageIndex).padStart(2, '0')}.bin`,
          expectedSize: BigInt((pageIndex + 1) * 64),
        },
      ],
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

describe('CatalogBrowseSession explicit prefetch handoff and isolation', () => {
  it('aborts an unrelated prefetch before dispatching a new directory RPC and isolates sibling sessions', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa1)
    const dirB = signedCatalogIdentity(0xb2)
    const dirC = signedCatalogIdentity(0xc3)
    const pagesA = await sealDirectoryPages(fixture, dirA, signedCatalogIdentity(0x41), 3, 0x10)
    const pagesB = await sealDirectoryPages(fixture, dirB, signedCatalogIdentity(0x42), 2, 0x20)
    const pagesC = await sealDirectoryPages(fixture, dirC, signedCatalogIdentity(0x43), 2, 0x30)

    const events: string[] = []
    const dirAPage1Started = deferred<void>()
    const dirAPage2Started = deferred<void>()
    const dirBPage1Started = deferred<void>()
    const releaseDirAPage1 = deferred<void>()
    const neverResolve = deferred<void>()

    const labelFor = (directoryId: Uint8Array): 'A' | 'B' | 'C' => {
      if (directoryId[0] === dirA[0]) return 'A'
      if (directoryId[0] === dirB[0]) return 'B'
      return 'C'
    }

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          const name = labelFor(request.directoryId)
          const label = `${name}#${request.pageIndex}`
          events.push(`fetch:${label}`)
          signal.addEventListener('abort', () => events.push(`abort:${label}`), { once: true })
          if (name === 'A' && request.pageIndex === 1) {
            dirAPage1Started.resolve()
            await releaseDirAPage1.promise
          } else if (name === 'A' && request.pageIndex === 2) {
            dirAPage2Started.resolve()
            await neverResolve.promise
          } else if (name === 'B' && request.pageIndex === 1) {
            dirBPage1Started.resolve()
            await neverResolve.promise
          }
          signal.throwIfAborted()
          if (name === 'A') return pagesA[request.pageIndex]!.object
          if (name === 'B') return pagesB[request.pageIndex]!.object
          return pagesC[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      await sessionA.browsePage(dirA, 0)
      await dirAPage1Started.promise

      // A sibling session owns an independent prefetch slot and never aborts sessionA's prefetch.
      await sessionB.browsePage(dirB, 0)
      await dirBPage1Started.promise
      expect(events).not.toContain('abort:A#1')

      // Switching sessionB to dirC aborts B#1 BEFORE dispatching C#0, while leaving A#1 untouched.
      events.length = 0
      await sessionB.browsePage(dirC, 0)
      expect(events.slice(0, 2)).toEqual(['abort:B#1', 'fetch:C#0'])
      expect(events).not.toContain('abort:A#1')

      // sessionA seamlessly adopts its still-in-flight A#1 prefetch, then starts prefetching A#2.
      const adoptA1 = sessionA.browsePage(dirA, 1)
      releaseDirAPage1.resolve()
      const pageA1 = await adoptA1
      expect(pageA1.pageIndex).toBe(1)
      expect(events).not.toContain('abort:A#1')
      await dirAPage2Started.promise

      // Returning to already-cached A#0 hits fast cache and immediately aborts the unrelated in-flight A#2 prefetch.
      expect(sessionA.peekCachedPage(dirA, 0)?.pageIndex).toBe(0)
      const cachedA0 = await sessionA.browsePage(dirA, 0)
      expect(cachedA0.pageIndex).toBe(0)
      expect(events).toContain('abort:A#2')
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })

  it('cancels both active foreground requests and background prefetches on cancel() or pre-aborted signals', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa2)
    const dirB = signedCatalogIdentity(0xb3)
    const pagesA = await sealDirectoryPages(fixture, dirA, signedCatalogIdentity(0x44), 3, 0x40)
    const pagesB = await sealDirectoryPages(fixture, dirB, signedCatalogIdentity(0x45), 2, 0x50)

    const aborted: string[] = []
    const dirAPage1Started = deferred<void>()
    const dirBPage0Started = deferred<void>()
    const neverResolve = deferred<void>()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          const isA = request.directoryId[0] === dirA[0]
          const label = `${isA ? 'A' : 'B'}#${request.pageIndex}`
          signal.addEventListener('abort', () => aborted.push(label), { once: true })
          if (isA && request.pageIndex === 1) {
            dirAPage1Started.resolve()
            await neverResolve.promise
          }
          if (!isA && request.pageIndex === 0) {
            dirBPage0Started.resolve()
            await neverResolve.promise
          }
          signal.throwIfAborted()
          return (isA ? pagesA : pagesB)[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Pre-aborted caller signal still releases the superseded background prefetch cleanly.
      await session.browsePage(dirA, 0)
      await dirAPage1Started.promise
      const abortedSignal = AbortSignal.abort(new DOMException('Already cancelled', 'AbortError'))
      await expect(session.browsePage(dirA, 1, { signal: abortedSignal })).rejects.toMatchObject({
        name: 'AbortError',
      })
      expect(aborted).toEqual(['A#1'])

      // session.cancel() aborts an in-flight foreground request even when no caller signal was passed.
      const pendingB0 = session.browsePage(dirB, 0)
      await dirBPage0Started.promise
      session.cancel(new DOMException('Session cancelled', 'AbortError'))
      await expect(pendingB0).rejects.toMatchObject({ name: 'AbortError' })
      expect(aborted).toEqual(['A#1', 'B#0'])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('adopts a matching in-flight foreground request while aborting the superseded caller and falls back if a busy prefetch yielded', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa3)
    const dirWide = signedCatalogIdentity(0xb4)
    const pagesA = await sealDirectoryPages(fixture, dirA, signedCatalogIdentity(0x46), 3, 0x60)
    const pagesWide = await sealDirectoryPages(fixture, dirWide, signedCatalogIdentity(0x47), 5, 0x70)

    const a0Started = deferred<void>()
    const releaseA0 = deferred<void>()
    const wideSaturated = deferred<void>()
    const releaseWide = deferred<void>()
    let a0Calls = 0
    let a0Aborted = 0
    let wideInFlight = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request, signal) => {
          if (request.directoryId[0] === dirWide[0]) {
            if (request.pageIndex >= 1 && request.pageIndex <= 3) {
              wideInFlight += 1
              if (wideInFlight === 3) wideSaturated.resolve()
              await releaseWide.promise
            }
            return pagesWide[request.pageIndex]!.object
          }
          if (request.pageIndex === 0) {
            a0Calls += 1
            signal.addEventListener('abort', () => { a0Aborted += 1 }, { once: true })
            a0Started.resolve()
            await releaseA0.promise
            signal.throwIfAborted()
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Saturate all 3 speculative slots so dirA#1's background prefetch will yield cleanly.
      const wideLoad = client.loadDirectory(dirWide)
      await wideSaturated.promise

      // Start foreground A#0, then supersede with a second foreground call for the SAME A#0.
      const firstA0 = session.browsePage(dirA, 0)
      await a0Started.promise

      const secondAbort = new AbortController()
      const secondA0 = session.browsePage(dirA, 0, { signal: secondAbort.signal })

      // Superseded caller rejects immediately while the underlying A#0 wire flight stays alive.
      await expect(firstA0).rejects.toMatchObject({ name: 'AbortError' })
      expect(a0Calls).toBe(1)
      expect(a0Aborted).toBe(0)

      // Jumping forward to A#1 while A#0 is still in-flight adopts A#0 as step 1 without aborting it.
      const jumpA1 = session.browsePage(dirA, 1)
      await expect(secondA0).rejects.toMatchObject({ name: 'AbortError' })
      expect(a0Calls).toBe(1)
      expect(a0Aborted).toBe(0)

      releaseA0.resolve()
      const resolvedA1 = await jumpA1
      expect(resolvedA1.pageIndex).toBe(1)
      expect(a0Calls).toBe(1)
      expect(a0Aborted).toBe(0)

      // Background prefetch for A#2 yielded to busy speculative slots; foreground browsePage(dirA, 2)
      // still falls back cleanly and succeeds on the reserved primary slot.
      const resolvedA2 = await session.browsePage(dirA, 2)
      expect(resolvedA2.pageIndex).toBe(2)

      releaseWide.resolve()
      await wideLoad
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})
