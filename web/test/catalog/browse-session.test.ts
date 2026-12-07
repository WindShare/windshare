import { describe, expect, it, vi } from 'vitest'

import { CatalogBrowseCoordinator } from '../../src/catalog/browse-session'
import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
} from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import {
  cachedPageIndicesViaSession,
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

function waitGateOrAbort(gate: Promise<void>, signal: AbortSignal): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(signal.reason)
      return
    }
    const onAbort = () => reject(signal.reason)
    signal.addEventListener('abort', onAbort, { once: true })
    void gate.then(() => {
      signal.removeEventListener('abort', onAbort)
      resolve()
    })
  })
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

  it('isolates synchronous caller abort-and-replace on the same directory and falls back if a busy prefetch yielded', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa3)
    const dirWide = signedCatalogIdentity(0xb4)
    const pagesA = await sealDirectoryPages(fixture, dirA, signedCatalogIdentity(0x46), 3, 0x60)
    const pagesWide = await sealDirectoryPages(fixture, dirWide, signedCatalogIdentity(0x47), 5, 0x70)

    const a0Attempt1Started = deferred<void>()
    const a0Attempt2Started = deferred<void>()
    const releaseA0Attempt3 = deferred<void>()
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
            const attempt = a0Calls
            const aborted = deferred<void>()
            signal.addEventListener('abort', () => {
              a0Aborted += 1
              aborted.resolve()
            }, { once: true })
            if (attempt === 1) {
              a0Attempt1Started.resolve()
              await aborted.promise
            } else if (attempt === 2) {
              a0Attempt2Started.resolve()
              await aborted.promise
            } else if (attempt === 3) {
              await releaseA0Attempt3.promise
            }
            signal.throwIfAborted()
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // Saturate all 3 speculative slots so dirA#2's background prefetch will yield cleanly.
      const wideLoad = client.loadDirectory(dirWide)
      await wideSaturated.promise

      // Synchronously aborting the previous caller before requesting the SAME page
      // must launch a clean fetch instead of poisoning the new caller with AbortError.
      const firstAbort = new AbortController()
      const firstA0 = session.browsePage(dirA, 0, { signal: firstAbort.signal })
      await a0Attempt1Started.promise

      const secondAbort = new AbortController()
      firstAbort.abort(new DOMException('A newer browse request replaced this one', 'AbortError'))
      const secondA0 = session.browsePage(dirA, 0, { signal: secondAbort.signal })
      await expect(firstA0).rejects.toMatchObject({ name: 'AbortError' })
      await a0Attempt2Started.promise
      expect(a0Calls).toBe(2)
      expect(a0Aborted).toBe(1)

      // Synchronously aborting before jumping forward in the same directory must also
      // start cleanly without inheriting the superseded request's AbortError.
      const thirdAbort = new AbortController()
      secondAbort.abort(new DOMException('A newer browse request replaced this one', 'AbortError'))
      const jumpA1 = session.browsePage(dirA, 1, { signal: thirdAbort.signal })
      await expect(secondA0).rejects.toMatchObject({ name: 'AbortError' })

      releaseA0Attempt3.resolve()
      const resolvedA1 = await jumpA1
      expect(resolvedA1.pageIndex).toBe(1)
      expect(a0Calls).toBe(3)
      expect(a0Aborted).toBe(2)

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

  it('preserves a matching next-page prefetch on cached revisit and isolates abort after adopting a prefetch', async () => {
    const fixture = createSignedCatalogFixture()
    const dirA = signedCatalogIdentity(0xa4)
    const pagesA = await sealDirectoryPages(fixture, dirA, signedCatalogIdentity(0x48), 3, 0x80)

    const a1Attempt1Started = deferred<void>()
    let a1Calls = 0
    let a1Aborted = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          if (request.pageIndex === 1) {
            a1Calls += 1
            const attempt = a1Calls
            const aborted = deferred<void>()
            signal.addEventListener('abort', () => {
              a1Aborted += 1
              aborted.resolve()
            }, { once: true })
            if (attempt === 1) {
              a1Attempt1Started.resolve()
              await aborted.promise
            }
            signal.throwIfAborted()
          }
          return pagesA[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirA, 0)
      await a1Attempt1Started.promise

      // Revisiting cached A#0 keeps its matching in-flight A#1 prefetch alive.
      expect((await session.browsePage(dirA, 0)).pageIndex).toBe(0)
      expect(a1Calls).toBe(1)
      expect(a1Aborted).toBe(0)

      // Adopting A#1 transfers cancellation ownership; aborting that caller synchronously
      // before jumping to A#2 must abort A#1 and resolve A#2 cleanly without AbortError.
      const adoptAbort = new AbortController()
      const adoptedA1 = session.browsePage(dirA, 1, { signal: adoptAbort.signal })

      const forwardAbort = new AbortController()
      adoptAbort.abort(new DOMException('A newer browse request replaced this one', 'AbortError'))
      const jumpA2 = session.browsePage(dirA, 2, { signal: forwardAbort.signal })

      await expect(adoptedA1).rejects.toMatchObject({ name: 'AbortError' })
      expect(a1Aborted).toBe(1)
      const pageA2 = await jumpA2
      expect(pageA2.pageIndex).toBe(2)
      expect(a1Calls).toBe(2)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('CatalogBrowseSession unified WireFlightPool prefetch handoff', () => {
  it('joins in-flight prefetch via WireFlightPool with 0 extra RPCs, immediate cancel abort, and concurrent jump-ahead pipelining', async () => {
    const fixture = createSignedCatalogFixture()
    const dirSame = signedCatalogIdentity(0xa8)
    const dirJump = signedCatalogIdentity(0xa9)
    const samePages = await sealDirectoryPages(fixture, dirSame, signedCatalogIdentity(0x4c), 4, 0xc0)
    const jumpPages = await sealDirectoryPages(fixture, dirJump, signedCatalogIdentity(0x4d), 6, 0xd0)

    const sameStarted = Array.from({ length: 4 }, () => deferred<void>())
    const sameGates = Array.from({ length: 4 }, () => deferred<void>())
    const sameFetched: number[] = []
    const sameAborted: number[] = []

    const jumpStarted = Array.from({ length: 6 }, () => deferred<void>())
    const jumpGates = Array.from({ length: 6 }, () => deferred<void>())
    const jumpFetched: number[] = []
    const jumpAborted: number[] = []
    let jumpActive = 0
    let jumpMaxConcurrent = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request, signal) => {
          const idx = request.pageIndex
          if (request.directoryId[0] === dirSame[0]) {
            sameFetched.push(idx)
            signal.addEventListener('abort', () => sameAborted.push(idx), { once: true })
            if (idx > 0) {
              sameStarted[idx]!.resolve()
              await waitGateOrAbort(sameGates[idx]!.promise, signal)
            }
            signal.throwIfAborted()
            return samePages[idx]!.object
          }
          jumpFetched.push(idx)
          signal.addEventListener('abort', () => jumpAborted.push(idx), { once: true })
          if (idx > 0) {
            jumpActive += 1
            jumpMaxConcurrent = Math.max(jumpMaxConcurrent, jumpActive)
            jumpStarted[idx]!.resolve()
            try {
              await waitGateOrAbort(jumpGates[idx]!.promise, signal)
            } finally {
              jumpActive -= 1
            }
          }
          signal.throwIfAborted()
          return jumpPages[idx]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // 1. Same-page handoff joins the active prefetch flight with 0 extra RPCs and 0 aborts.
      await session.browsePage(dirSame, 0)
      await sameStarted[1]!.promise
      expect(sameFetched).toEqual([0, 1])

      const takePage1 = session.browsePage(dirSame, 1)
      expect(sameFetched).toEqual([0, 1])
      expect(sameAborted).toEqual([])
      sameGates[1]!.resolve()
      expect((await takePage1).pageIndex).toBe(1)

      // 2. Cancelling a foreground request that took over a prefetch immediately aborts the underlying RPC.
      await sameStarted[2]!.promise
      expect(sameFetched).toEqual([0, 1, 2])
      const cancelPage2 = new AbortController()
      const takePage2 = session.browsePage(dirSame, 2, { signal: cancelPage2.signal })
      expect(sameFetched).toEqual([0, 1, 2])
      expect(sameAborted).toEqual([])

      cancelPage2.abort(new DOMException('Cancelled foreground', 'AbortError'))
      expect(sameAborted).toEqual([2])
      await expect(takePage2).rejects.toMatchObject({ name: 'AbortError' })

      // 3. Jumping to page 4 while page 1 is prefetching joins page 1 and pipelines pages 2-3 concurrently.
      await session.browsePage(dirJump, 0)
      await jumpStarted[1]!.promise
      expect(jumpFetched).toEqual([0, 1])

      const jumpTo4 = session.browsePage(dirJump, 4)
      await Promise.all([jumpStarted[2]!.promise, jumpStarted[3]!.promise])
      expect(jumpMaxConcurrent).toBe(3)
      expect(jumpAborted).toEqual([])
      expect(jumpFetched).toEqual([0, 1, 2, 3])

      jumpGates[1]!.resolve()
      jumpGates[2]!.resolve()
      jumpGates[3]!.resolve()
      await jumpStarted[4]!.promise
      jumpGates[4]!.resolve()

      expect((await jumpTo4).pageIndex).toBe(4)
      expect(jumpFetched.filter((idx) => idx <= 4)).toEqual([0, 1, 2, 3, 4])
      expect(jumpAborted).toEqual([])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps in-flight prefetch alive across an async boundary before joinActive and aborts immediately on foreground cancel', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xab)
    const pages = await sealDirectoryPages(fixture, dirId, signedCatalogIdentity(0x4f), 4, 0xf0)

    const started = Array.from({ length: 4 }, () => deferred<void>())
    const gates = Array.from({ length: 4 }, () => deferred<void>())
    const fetched: number[] = []
    const aborted: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request, signal) => {
          const idx = request.pageIndex
          fetched.push(idx)
          signal.addEventListener('abort', () => aborted.push(idx), { once: true })
          if (idx > 0) {
            started[idx]!.resolve()
            await waitGateOrAbort(gates[idx]!.promise, signal)
          }
          signal.throwIfAborted()
          return pages[idx]!.object
        },
      },
    })

    let beforeJoinGate: Deferred<void> | undefined
    const originalBrowsePage = CatalogBrowseCoordinator.prototype.browsePage
    const browseSpy = vi.spyOn(CatalogBrowseCoordinator.prototype, 'browsePage').mockImplementation(
      async function (this: CatalogBrowseCoordinator, directoryId, directoryIdText, pageIndex, options) {
        if (beforeJoinGate !== undefined) {
          const gate = beforeJoinGate
          beforeJoinGate = undefined
          if (options?.signal !== undefined) {
            await waitGateOrAbort(gate.promise, options.signal)
          } else {
            await gate.promise
          }
        }
        return originalBrowsePage.call(this, directoryId, directoryIdText, pageIndex, options)
      },
    )

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await started[1]!.promise
      expect(fetched).toEqual([0, 1])

      // 1. An async pause before WireFlightPool.joinActive must not abort or duplicate in-flight page 1.
      const gate1 = deferred<void>()
      beforeJoinGate = gate1
      const takePage1 = session.browsePage(dirId, 1)
      await Promise.resolve()
      expect(aborted).toEqual([])
      expect(fetched).toEqual([0, 1])

      gate1.resolve()
      gates[1]!.resolve()
      expect((await takePage1).pageIndex).toBe(1)
      expect(aborted).toEqual([])
      await started[2]!.promise
      expect(fetched).toEqual([0, 1, 2])

      // 2. If page 2 prefetch completes during the async pause before joinActive, browsePage hits cache with 0 extra RPCs.
      const gate2 = deferred<void>()
      beforeJoinGate = gate2
      const takePage2 = session.browsePage(dirId, 2)
      gates[2]!.resolve()
      await vi.waitFor(() => expect(session.peekCachedPage(dirId, 2)?.pageIndex).toBe(2))
      gate2.resolve()
      expect((await takePage2).pageIndex).toBe(2)
      expect(aborted).toEqual([])
      await started[3]!.promise
      expect(fetched).toEqual([0, 1, 2, 3])

      // 3. Foreground cancellation during the async pause still aborts the underlying page 3 RPC synchronously.
      const gate3 = deferred<void>()
      beforeJoinGate = gate3
      const cancelPage3 = new AbortController()
      const takePage3 = session.browsePage(dirId, 3, { signal: cancelPage3.signal })
      expect(aborted).toEqual([])
      cancelPage3.abort(new DOMException('Cancelled before join', 'AbortError'))
      expect(aborted).toEqual([3])
      await expect(takePage3).rejects.toMatchObject({ name: 'AbortError' })
    } finally {
      browseSpy.mockRestore()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('adopts an in-flight prefetch into a jump-ahead pipeline across an async boundary without aborting or duplicating RPCs', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xac)
    const pages = await sealDirectoryPages(fixture, dirId, signedCatalogIdentity(0x50), 4, 0xd8)

    const started = Array.from({ length: 4 }, () => deferred<void>())
    const gates = Array.from({ length: 4 }, () => deferred<void>())
    const fetched: number[] = []
    const aborted: number[] = []

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request, signal) => {
          const idx = request.pageIndex
          fetched.push(idx)
          signal.addEventListener('abort', () => aborted.push(idx), { once: true })
          if (idx > 0) {
            started[idx]!.resolve()
            await waitGateOrAbort(gates[idx]!.promise, signal)
          }
          signal.throwIfAborted()
          return pages[idx]!.object
        },
      },
    })

    let beforeJoinGate: Deferred<void> | undefined
    const originalBrowsePage = CatalogBrowseCoordinator.prototype.browsePage
    const browseSpy = vi.spyOn(CatalogBrowseCoordinator.prototype, 'browsePage').mockImplementation(
      async function (this: CatalogBrowseCoordinator, directoryId, directoryIdText, pageIndex, options) {
        if (beforeJoinGate !== undefined) {
          const gate = beforeJoinGate
          beforeJoinGate = undefined
          await gate.promise
        }
        return originalBrowsePage.call(this, directoryId, directoryIdText, pageIndex, options)
      },
    )

    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      await started[1]!.promise
      expect(fetched).toEqual([0, 1])

      const gateJump = deferred<void>()
      beforeJoinGate = gateJump
      const jumpTo3 = session.browsePage(dirId, 3)
      await Promise.resolve()
      expect(aborted).toEqual([])
      expect(fetched).toEqual([0, 1])

      gateJump.resolve()
      await Promise.all([started[2]!.promise, started[3]!.promise])
      expect(aborted).toEqual([])
      expect(fetched).toEqual([0, 1, 2, 3])

      gates[1]!.resolve()
      gates[2]!.resolve()
      gates[3]!.resolve()
      expect((await jumpTo3).pageIndex).toBe(3)
      expect(aborted).toEqual([])
      expect(fetched).toEqual([0, 1, 2, 3])
    } finally {
      browseSpy.mockRestore()
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('keeps pre-slot browseCache publishing intact when foreground browsePage adopts an in-flight prefetch', async () => {
    const fixture = createSignedCatalogFixture()
    const targetDir = signedCatalogIdentity(0xad)
    const evictDir = signedCatalogIdentity(0xae)
    const targetPages = await sealDirectoryPages(fixture, targetDir, signedCatalogIdentity(0x51), 3, 0xe0)
    const evictPages = await sealDirectoryPages(fixture, evictDir, signedCatalogIdentity(0x52), 1, 0xe8)
    const prefetchPage2Started = deferred<void>()
    const releasePrefetchPage2 = deferred<void>()
    const reloadPage1Started = deferred<void>()
    const releaseReloadPage1 = deferred<void>()
    let targetPage1Calls = 0
    let targetPage2Calls = 0

    // Holds 2 single-entry pages (~3.4 KiB); maximumConcurrentLoads=3 sets speculativeLimit=2.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 3,
      store: new MemoryCatalogPageStore(),
      browseCacheLimits: { maxBytes: 4_000, maxCursors: 4 },
      operations: {
        fetchPage: async (request) => {
          if (request.directoryId[0] === evictDir[0]) return evictPages[0]!.object
          if (request.pageIndex === 1) {
            targetPage1Calls += 1
            if (targetPage1Calls === 2) {
              reloadPage1Started.resolve()
              await releaseReloadPage1.promise
            }
          } else if (request.pageIndex === 2) {
            targetPage2Calls += 1
            if (targetPage2Calls === 1) {
              prefetchPage2Started.resolve()
              await releasePrefetchPage2.promise
            }
          }
          return targetPages[request.pageIndex]!.object
        },
      },
    })

    const sessionA = client.createBrowseSession()
    const sessionB = client.createBrowseSession()
    try {
      await sessionA.browsePage(targetDir, 0)
      await sessionA.browsePage(targetDir, 1)
      await prefetchPage2Started.promise

      // Promote page 0 and evict page 1 without disturbing parked cursor@2 or sessionA's page-2 prefetch.
      await sessionB.browsePage(targetDir, 0)
      await sessionB.browsePage(evictDir, 0)

      // Foreground adoption joins page 2 without aborting the prefetch's publishPlan signal.
      const adoptedPage2 = sessionA.browsePage(targetDir, 2)
      const loadTask = client.loadDirectory(targetDir)
      await reloadPage1Started.promise

      // Settling page 2 must publish into browseCache before slot release wakes loadDirectory's pipeline.
      releasePrefetchPage2.resolve()
      expect((await adoptedPage2).pageIndex).toBe(2)

      releaseReloadPage1.resolve()
      const committed = await loadTask
      expect(committed.pageCount).toBe(3)
      expect(targetPage2Calls).toBe(1)
    } finally {
      sessionA.cancel()
      sessionB.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('CatalogBrowseCoordinator multi-page pipeline replay', () => {
  it('pipelines multi-page rewinds after findEntry or eviction concurrently instead of serial 1-page-per-RTT replay', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xa4)
    const pages = await sealDirectoryPages(fixture, dirId, signedCatalogIdentity(0x48), 8, 0x80)

    const fetched: number[] = []
    const rewindStarted = Array.from({ length: 8 }, () => deferred<void>())
    const rewindGates = Array.from({ length: 8 }, () => deferred<void>())
    let gateRewind = false
    let activeFetches = 0
    let maxConcurrentRewind = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request) => {
          const idx = request.pageIndex
          fetched.push(idx)
          if (gateRewind && idx > 0) {
            activeFetches += 1
            maxConcurrentRewind = Math.max(maxConcurrentRewind, activeFetches)
            rewindStarted[idx]!.resolve()
            try {
              await rewindGates[idx]!.promise
            } finally {
              activeFetches -= 1
            }
          }
          return pages[idx]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // findEntry hitting page 6 retains (5, 6) and parks cursor@7 without caching 0..4.
      const hit = await client.findEntry(dirId, 'entry-06.bin')
      expect(hit?.page.pageIndex).toBe(6)
      expect(cachedPageIndicesViaSession(client, dirId, 8)).toEqual([5, 6])

      // First step back (6 -> 5) resolves in 0 RTT from retained k - 1.
      const beforePrev1 = fetched.length
      const page5 = await session.browsePage(dirId, 5)
      expect(page5.pageIndex).toBe(5)
      expect(fetched.slice(beforePrev1)).toEqual([])

      // Second step back (5 -> 4) must replay 0..4; pages 1..3 run concurrently via the
      // bounded sliding-window pipeline (window = 3), not serially 1 RTT at a time.
      const beforePrev2 = fetched.length
      gateRewind = true
      const rewindTo4 = session.browsePage(dirId, 4)

      await Promise.all([
        rewindStarted[1]!.promise,
        rewindStarted[2]!.promise,
        rewindStarted[3]!.promise,
      ])
      expect(maxConcurrentRewind).toBe(3)
      expect(fetched.slice(beforePrev2)).toEqual([0, 1, 2, 3])

      rewindGates[1]!.resolve()
      rewindGates[2]!.resolve()
      rewindGates[3]!.resolve()
      await rewindStarted[4]!.promise
      rewindGates[4]!.resolve()

      const page4 = await rewindTo4
      expect(page4.pageIndex).toBe(4)
      expect(fetched.slice(beforePrev2)).toEqual([0, 1, 2, 3, 4])
      expect(cachedPageIndicesViaSession(client, dirId, 8)).toEqual([0, 1, 2, 3, 4, 5, 6])

      // Continuing backward through 3..0 now hits cache in 0 RTT.
      gateRewind = false
      const beforeCachedBack = fetched.length
      for (const pageIndex of [3, 2, 1, 0]) {
        expect((await session.browsePage(dirId, pageIndex)).pageIndex).toBe(pageIndex)
      }
      expect(fetched.slice(beforeCachedBack)).toEqual([])

      // Jumping forward to page 7 still reuses the preserved parked cursor@7 (1 RPC only).
      const beforePage7 = fetched.length
      const page7 = await session.browsePage(dirId, 7)
      expect(page7.pageIndex).toBe(7)
      expect(fetched.slice(beforePage7)).toEqual([7])
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })

  it('aborts pipelined multi-page rewinds cleanly, converges on mid-pipeline loadDirectory commit, and reports protocol violations', async () => {
    const fixture = createSignedCatalogFixture()
    const abortDir = signedCatalogIdentity(0xa5)
    const commitDir = signedCatalogIdentity(0xa6)
    const badDir = signedCatalogIdentity(0xa7)
    const abortPages = await sealDirectoryPages(fixture, abortDir, signedCatalogIdentity(0x49), 6, 0x90)
    const commitPages = await sealDirectoryPages(fixture, commitDir, signedCatalogIdentity(0x4a), 6, 0xa0)
    const badGen = signedCatalogIdentity(0x4b)
    const badPage0 = await fixture.sealPage({
      directoryId: badDir,
      generation: badGen,
      pageIndex: 0,
      pageCount: 4,
      previousCommitment: new Uint8Array(32),
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb0), name: 'a.bin', expectedSize: 1n }],
    })
    const badPage1 = await fixture.sealPage({
      directoryId: badDir,
      generation: badGen,
      pageIndex: 1,
      pageCount: 4,
      previousCommitment: badPage0.commitment,
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb1), name: 'b.bin', expectedSize: 2n }],
    })
    const badPage2 = await fixture.sealPage({
      directoryId: badDir,
      generation: badGen,
      pageIndex: 2,
      pageCount: 4,
      previousCommitment: badPage1.commitment,
      omittedCount: 9n, // Protocol violation: omittedCount changed mid-generation.
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb2), name: 'c.bin', expectedSize: 3n }],
    })
    const badPage3 = await fixture.sealPage({
      directoryId: badDir,
      generation: badGen,
      pageIndex: 3,
      pageCount: 4,
      previousCommitment: badPage2.commitment,
      omittedCount: 1n,
      entries: [{ kind: 'file', id: signedCatalogIdentity(0xb3), name: 'd.bin', expectedSize: 4n }],
    })
    const badPages = [badPage0, badPage1, badPage2, badPage3]

    const abortStarted = Array.from({ length: 4 }, () => deferred<void>())
    const abortedPages: number[] = []
    const commitPage1Started = deferred<void>()
    const releaseCommitPage1 = deferred<void>()
    const commitFetched: number[] = []
    const protocolFailures: unknown[] = []
    const store = new MemoryCatalogPageStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      store,
      operations: {
        failProtocol: async (reason) => {
          protocolFailures.push(reason)
        },
        fetchPage: async (request, signal) => {
          if (request.directoryId[0] === abortDir[0]) {
            if (request.pageIndex === 0) return abortPages[0]!.object
            abortStarted[request.pageIndex]?.resolve()
            return new Promise<Uint8Array<ArrayBuffer>>((_resolve, reject) => {
              signal.addEventListener('abort', () => {
                abortedPages.push(request.pageIndex)
                reject(signal.reason)
              }, { once: true })
            })
          }
          if (request.directoryId[0] === commitDir[0]) {
            commitFetched.push(request.pageIndex)
            if (request.pageIndex === 1) {
              commitPage1Started.resolve()
              await releaseCommitPage1.promise
            }
            return commitPages[request.pageIndex]!.object
          }
          return badPages[request.pageIndex]!.object
        },
      },
    })

    const session = client.createBrowseSession()
    try {
      // 1. Caller abort cancels all in-flight pipeline workers immediately.
      const abortController = new AbortController()
      const pendingAbort = session.browsePage(abortDir, 5, { signal: abortController.signal })
      await Promise.all([abortStarted[1]!.promise, abortStarted[2]!.promise, abortStarted[3]!.promise])
      abortController.abort(new DOMException('Cancelled rewind', 'AbortError'))
      await expect(pendingAbort).rejects.toMatchObject({ name: 'AbortError' })
      expect(abortedPages.sort((a, b) => a - b)).toEqual([1, 2, 3])

      // 2. Concurrent loadDirectory commit mid-pipeline shares in-flight pages and converges cleanly.
      const pendingBrowse = session.browsePage(commitDir, 4)
      await commitPage1Started.promise
      const loadTask = client.loadDirectory(commitDir)
      releaseCommitPage1.resolve()
      const [committed, page4] = await Promise.all([loadTask, pendingBrowse])
      expect(committed.pageCount).toBe(6)
      expect(page4.pageIndex).toBe(4)
      expect(commitFetched.filter((idx) => idx === 1)).toEqual([1])

      // 3. Protocol violation on an intermediate pipelined page invokes failProtocol and rejects.
      await expect(session.browsePage(badDir, 3)).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})

describe('CatalogBrowseSession.peekCachedPage boundary semantics', () => {
  it('validates arguments consistently before and after close while returning undefined on valid misses', async () => {
    const fixture = createSignedCatalogFixture()
    const dirId = signedCatalogIdentity(0xaa)
    const pages = await sealDirectoryPages(fixture, dirId, signedCatalogIdentity(0x4e), 2, 0xe0)
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request) => pages[request.pageIndex]!.object,
      },
    })
    const session = client.createBrowseSession()
    try {
      await session.browsePage(dirId, 0)
      expect(session.peekCachedPage(dirId, 0)?.pageIndex).toBe(0)
      expect(session.peekCachedPage(dirId, 99)).toBeUndefined()
      expect(() => session.peekCachedPage(new Uint8Array(16), 0)).toThrow(TypeError)
      expect(() => session.peekCachedPage(new Uint8Array(3), 0)).toThrow(TypeError)
      expect(() => session.peekCachedPage(dirId, -1)).toThrow(RangeError)
      expect(() => session.peekCachedPage(dirId, 1.5)).toThrow(RangeError)
      expect(() => session.peekCachedPage(dirId, Number.NaN)).toThrow(RangeError)

      client.close()
      expect(session.peekCachedPage(dirId, 0)).toBeUndefined()
      expect(() => session.peekCachedPage(new Uint8Array(16), 0)).toThrow(TypeError)
      expect(() => session.peekCachedPage(new Uint8Array(3), 0)).toThrow(TypeError)
      expect(() => session.peekCachedPage(dirId, -1)).toThrow(RangeError)
      expect(() => session.peekCachedPage(dirId, 1.5)).toThrow(RangeError)
      expect(() => session.peekCachedPage(dirId, Number.NaN)).toThrow(RangeError)
    } finally {
      session.cancel()
      client.close()
      fixture.close()
    }
  })
})
