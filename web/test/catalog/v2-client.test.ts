import { createEd25519Verifier } from '../../src/crypto/ed25519'
import { describe, expect, it, vi } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  withCatalogLoadLock,
} from '../../src/catalog/client'
import {
  MemoryCatalogPageStore,
  CatalogPageStoreError,
  type CatalogPageStore,
  type CommittedDirectory,
} from '../../src/catalog/page-store'
import {
  PATH_POLICY,
  type CatalogPage,
  type ShareDescriptor,
} from '../../src/catalog/records'
import {
  CatalogProtocolError,
  decodePreloadedRootPage,
  seedPreloadedRootPage,
  validateCatalogPageOrder,
} from '../../src/catalog/root-preload'
import { CborError } from '../../src/protocol/cbor'
import { ProtocolViolationError } from '../../src/protocol/error'
import { contentPayload } from '../protocol/delivery-vectors'
import { b64ToBytes, loadVectorFile, type VectorCase } from '../vectors'
import { createSignedRootCollisionFixture } from './signed-root-collision-fixture'
import { createSignedCatalogFixture, signedCatalogIdentity } from './signed-catalog-fixture'
import { runSignedCatalogOwnershipProbe } from './signed-catalog-ownership-probe'

interface IdentityVector extends VectorCase {

  readonly senderPublicKeyB64: string
  readonly shareInstanceB64: string
}

function bytes(encoded: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(b64ToBytes(encoded))
}

describe('v2 catalog multi-receiver ownership', () => {
  it('reports cross-page and cross-directory ownership collisions as protocol failures', async () => {
    await expect(runSignedCatalogOwnershipProbe(new MemoryCatalogPageStore())).resolves.toEqual({
      crossPageNameRejected: true,
      crossPageNodeRejected: true,
      crossDirectoryNodeRejected: true,
      everyCollisionReportedAsProtocol: true,
      firstDirectoryCommitSurvived: true,
    })
  })

  it('rejects an authenticated page that reintroduces the synthetic root as a child', async () => {
    const fixture = await createSignedRootCollisionFixture()
    const store = new MemoryCatalogPageStore()
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async () => fixture.catalogObject,
        failProtocol: async (reason) => { protocolFailures.push(reason) },
      },
      store,
    })
    try {
      await expect(client.loadDirectory(fixture.descriptor.syntheticRoot))
        .rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(protocolFailures[0]).toMatchObject({
        message: 'Catalog entry reuses the synthetic-root identity',
      })
      await expect(store.loadDirectory(fixture.descriptor.syntheticRootId))
        .resolves.toBeUndefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('cleans up a late fetch after the last waiter cancels without staging or committing', async () => {
    const fixture = await createSignedRootCollisionFixture()
    const fetchStarted = deferred<void>()
    const lateFetch = deferred<Uint8Array<ArrayBuffer>>()
    const store = new ObservedCatalogStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async () => {
          fetchStarted.resolve()
          return lateFetch.promise
        },
      },
      store,
    })
    const cancellation = new AbortController()
    const load = client.loadDirectory(fixture.descriptor.syntheticRoot, {
      signal: cancellation.signal,
    })
    await fetchStarted.promise
    cancellation.abort(new DOMException('receiver left', 'AbortError'))
    await expect(load).rejects.toMatchObject({ name: 'AbortError' })

    lateFetch.resolve(fixture.catalogObject)
    await store.aborted.promise
    expect(store.stages).toBe(0)
    expect(store.commits).toBe(0)
    client.close()
    fixture.close()
  })

  it('keeps storage open until a late fetch observes client close and removes staging', async () => {
    const fixture = await createSignedRootCollisionFixture()
    const fetchStarted = deferred<void>()
    const lateFetch = deferred<Uint8Array<ArrayBuffer>>()
    const store = new ObservedCatalogStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async () => {
          fetchStarted.resolve()
          return lateFetch.promise
        },
      },
      store,
    })
    const load = client.loadDirectory(fixture.descriptor.syntheticRoot)
    await fetchStarted.promise
    client.close()
    expect(store.closes).toBe(0)

    lateFetch.resolve(fixture.catalogObject)
    await expect(load).rejects.toMatchObject({ name: 'AbortError' })
    await store.closed.promise
    expect(store.stages).toBe(0)
    expect(store.commits).toBe(0)
    expect(store.aborts).toBe(1)
    fixture.close()
  })

  it('aborts staged authority when cancellation arrives while stage persistence is pending', async () => {
    const fixture = catalogVectorFixture()
    const stageGate = deferred<void>()
    const store = new ObservedCatalogStore(stageGate.promise)
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage: async () => fixture.catalogPayload },
      store,
    })
    const cancellation = new AbortController()
    const load = client.loadDirectory(fixture.directoryId, { signal: cancellation.signal })
    await store.staged.promise
    cancellation.abort(new DOMException('receiver left during stage', 'AbortError'))
    await expect(load).rejects.toMatchObject({ name: 'AbortError' })

    stageGate.resolve()
    await store.aborted.promise
    expect(store.stages).toBe(1)
    expect(store.commits).toBe(0)
    client.close()
  })

  it('keeps a committed directory published when its last waiter cancels at the commit boundary', async () => {
    const fixture = catalogVectorFixture()
    const cancellation = new AbortController()
    let observerLoad: Promise<CommittedDirectory> | undefined
    const store = new ObservedCatalogStore(undefined, undefined, () => {
      observerLoad = observer.loadDirectory(fixture.directoryId)
      cancellation.abort(new DOMException('receiver left after publication', 'AbortError'))
    })
    const publisher = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage: async () => fixture.catalogPayload },
      store,
    })
    const observer = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage: async () => { throw new Error('committed directory was refetched') } },
      store,
    })

    const publishing = publisher.loadDirectory(fixture.directoryId, { signal: cancellation.signal })
    await expect(publishing).rejects.toMatchObject({ name: 'AbortError' })
    const pendingObserver = observerLoad
    if (pendingObserver === undefined) throw new Error('commit boundary did not start the observer')
    const committed = await pendingObserver
    // Drain the publisher's exclusive load lock before closing the store so any
    // late post-commit abort would have run while the committed page is verified.
    await withCatalogLoadLock(
      JSON.stringify(['windshare:v2:catalog', fixture.descriptor.shareInstanceId, committed.directoryIdText]),
      new AbortController().signal,
      async () => undefined,
    )

    expect(store.commits).toBe(1)
    expect(store.aborts).toBe(0)
    await expect(observer.page(committed, 0)).resolves.toBeDefined()
    await expect(store.loadPage(committed, 0)).resolves.toBeDefined()

    publisher.close()
    await store.closed.promise
    expect(store.aborts).toBe(0)
    observer.close()
  })

  it('keeps a local page-store failure out of authenticated protocol failure handling', async () => {
    const fixture = catalogVectorFixture()
    const localFailure = new CatalogPageStoreError(
      'local-storage',
      'IndexedDB quota unavailable',
    )
    const store = new ObservedCatalogStore(undefined, localFailure)
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async () => fixture.catalogPayload,
        failProtocol: async (reason) => { protocolFailures.push(reason) },
      },
      store,
    })
    await expect(client.loadDirectory(fixture.directoryId)).rejects.toBe(localFailure)
    expect(protocolFailures).toEqual([])
    expect(store.aborts).toBe(1)
    client.close()
  })

  it('serializes the first load and reuses the committed directory', async () => {
    const identity = loadVectorFile(
      new URL('../../../core/testvectors/v2-identity.json', import.meta.url),
    ).cases[0] as IdentityVector
    const catalogPayload = contentPayload('catalog-page')
    const directoryId = Uint8Array.from({ length: 16 }, (_, index) => 0x50 + index)
    const descriptor: ShareDescriptor = Object.freeze({
      wireVersion: 2,
      suite: 2,
      shareInstance: bytes(identity.shareInstanceB64),
      shareInstanceId: 'vector-share',
      syntheticRoot: directoryId,
      syntheticRootId: 'vector-root',
      chunkSize: 1 << 20,
      capabilities: 0n,
      sender: createEd25519Verifier(bytes(identity.senderPublicKeyB64)),
      createdAtSeconds: 1n,
      pathPolicy: PATH_POLICY,
    })
    const store = new MemoryCatalogPageStore()
    let fetches = 0
    const operations = {
      fetchPage: async () => {
        fetches += 1
        await Promise.resolve()
        return catalogPayload
      },
    }
    const options = {
      descriptor,

      operations,
      store,
      storageIdentity: 'capability-authority',
    }
    const first = new CatalogClient(options)
    const second = new CatalogClient(options)

    const [left, right] = await Promise.all([
      first.loadDirectory(directoryId),
      second.loadDirectory(directoryId),
    ])

    expect(fetches).toBe(1)
    expect(right).toEqual(left)
    first.close()
    second.close()
  })

  it('keeps the process-local lock published when a queued receiver cancels', async () => {
    let releaseFirst!: () => void
    const firstGate = new Promise<void>((resolve) => {
      releaseFirst = resolve
    })
    const entries: string[] = []
    const first = withCatalogLoadLock(
      'cancel-safe-lock',
      new AbortController().signal,
      async () => {
        entries.push('first')
        await firstGate
        return 'first'
      },
    )
    await Promise.resolve()
    const cancelledController = new AbortController()
    const cancelled = withCatalogLoadLock(
      'cancel-safe-lock',
      cancelledController.signal,
      async () => {
        entries.push('cancelled')
        return 'cancelled'
      },
    )
    const cancelledRejection = expect(cancelled).rejects.toMatchObject({ name: 'AbortError' })
    const third = withCatalogLoadLock(
      'cancel-safe-lock',
      new AbortController().signal,
      async () => {
        entries.push('third')
        return 'third'
      },
    )
    cancelledController.abort(new DOMException('receiver left', 'AbortError'))
    await cancelledRejection
    await Promise.resolve()

    expect(entries).toEqual(['first'])
    releaseFirst()
    await expect(first).resolves.toBe('first')
    await expect(third).resolves.toBe('third')
    expect(entries).toEqual(['first', 'third'])
  })

  it('isolates hostile scan-progress listeners from the catalog operation and each other', async () => {
    const identity = loadVectorFile(
      new URL('../../../core/testvectors/v2-identity.json', import.meta.url),
    ).cases[0] as IdentityVector
    const catalogPayload = contentPayload('catalog-page')
    const directoryId = Uint8Array.from({ length: 16 }, (_, index) => 0x50 + index)
    const descriptor: ShareDescriptor = Object.freeze({
      wireVersion: 2,
      suite: 2,
      shareInstance: bytes(identity.shareInstanceB64),
      shareInstanceId: 'vector-share',
      syntheticRoot: directoryId,
      syntheticRootId: 'vector-root',
      chunkSize: 1 << 20,
      capabilities: 0n,
      sender: createEd25519Verifier(bytes(identity.senderPublicKeyB64)),
      createdAtSeconds: 1n,
      pathPolicy: PATH_POLICY,
    })
    const client = new CatalogClient({
      descriptor,
      operations: {
        fetchPage: async (_request, _signal, onProgress) => {
          onProgress?.({
            directoryId,
            attemptId: Uint8Array.from({ length: 16 }, () => 0x31),
            discoveredEntries: 257n,
          })
          return catalogPayload
        },
      },
      store: new MemoryCatalogPageStore(),
    })
    client.subscribeScanProgress((progress) => {
      progress.directoryId[0] = 0
      throw new Error('hostile listener')
    })
    const observed: number[] = []
    client.subscribeScanProgress((progress) => observed.push(progress.directoryId[0] ?? 0))

    await expect(client.loadDirectory(directoryId)).resolves.toBeDefined()
    expect(observed).toEqual([0x50])
    client.close()
  })

  it('skips navigator.locks when backed by a process-local store even if Web Locks denies access', async () => {
    const fixture = catalogVectorFixture()
    const request = vi.fn(async () => {
      throw new DOMException('Access to the Locks API is denied in this context', 'SecurityError')
    })
    const originalLocks = Object.getOwnPropertyDescriptor(globalThis.navigator, 'locks')
    Object.defineProperty(globalThis.navigator, 'locks', {
      configurable: true,
      value: { request },
    })
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage: async () => fixture.catalogPayload },
      store: new MemoryCatalogPageStore(),
    })
    try {
      const committed = await client.loadDirectory(fixture.directoryId)
      expect(committed.pageCount).toBe(1)
      expect(request).not.toHaveBeenCalled()
    } finally {
      client.close()
      if (originalLocks === undefined) {
        delete (globalThis.navigator as { locks?: unknown }).locks
      } else {
        Object.defineProperty(globalThis.navigator, 'locks', originalLocks)
      }
    }
  })

  it('rejects page and entry iteration with CatalogClientError once closed', async () => {
    const fixture = catalogVectorFixture()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage: async () => fixture.catalogPayload },
      store: new MemoryCatalogPageStore(),
    })
    const committed = await client.loadDirectory(fixture.directoryId)
    const multiPageHandle = Object.freeze({ ...committed, pageCount: 2 })

    const iterator = client.pages(multiPageHandle)
    const first = await iterator.next()
    expect(first.done).toBe(false)

    client.close()
    await expect(iterator.next()).rejects.toThrow('Catalog client is closed')
    await expect(client.pages(committed).next()).rejects.toBeInstanceOf(CatalogClientError)
    await expect(client.entries(committed).next()).rejects.toBeInstanceOf(CatalogClientError)
    await expect(client.page(committed, 0)).rejects.toBeInstanceOf(CatalogClientError)
  })
})

describe('v2 catalog preloaded root admission', () => {
  it('decodes and seeds a single-page synthetic root once so CatalogClient serves it without RPCs', async () => {
    const fixture = catalogVectorFixture()
    const store = new ObservedCatalogStore()
    const page = await decodePreloadedRootPage(fixture.descriptor, fixture.catalogPayload)
    const committed = await seedPreloadedRootPage(store, fixture.descriptor, page)
    expect(store.stages).toBe(1)
    expect(store.commits).toBe(1)
    expect(store.aborts).toBe(0)

    await expect(
      seedPreloadedRootPage(store, fixture.descriptor, page),
    ).resolves.toEqual(committed)
    expect(store.stages).toBe(1)
    expect(store.commits).toBe(1)
    expect(store.aborts).toBe(0)

    const fetchPage = vi.fn(async () => {
      throw new Error('preloaded root must be served without LIST_CHILDREN')
    })
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: { fetchPage },
      store,
      storageIdentity: 'preload-single-pass',
    })
    try {
      const loaded = await client.loadDirectory(fixture.directoryId)
      expect(loaded).toEqual(committed)
      expect(fetchPage).not.toHaveBeenCalled()
      await expect(client.page(loaded, 0)).resolves.toBeDefined()
    } finally {
      client.close()
    }
  })

  it('rejects conflicting committed roots and cached failures as local-storage without clearing committed state', async () => {
    const fixture = catalogVectorFixture()
    const page = await decodePreloadedRootPage(fixture.descriptor, fixture.catalogPayload)

    const committedStore = new ObservedCatalogStore()
    try {
      const committed = await seedPreloadedRootPage(committedStore, fixture.descriptor, page)
      const conflictingGeneration = page.generation.slice()
      conflictingGeneration[0] = (conflictingGeneration[0] ?? 0) ^ 0xff
      await expect(
        seedPreloadedRootPage(committedStore, fixture.descriptor, {
          ...page,
          generation: conflictingGeneration,
        }),
      ).rejects.toMatchObject({ name: 'CatalogPageStoreError', kind: 'local-storage' })

      const conflictingCommitment = page.objectCommitment.slice()
      conflictingCommitment[0] = (conflictingCommitment[0] ?? 0) ^ 0xff
      await expect(
        seedPreloadedRootPage(committedStore, fixture.descriptor, {
          ...page,
          objectCommitment: conflictingCommitment,
        }),
      ).rejects.toMatchObject({ name: 'CatalogPageStoreError', kind: 'local-storage' })

      expect(committedStore.stages).toBe(1)
      expect(committedStore.commits).toBe(1)
      expect(committedStore.aborts).toBe(0)
      await expect(committedStore.loadDirectory(page.directoryIdText)).resolves.toEqual(committed)
    } finally {
      committedStore.close()
    }

    const failedStore = new ObservedCatalogStore()
    try {
      const attemptId = Uint8Array.from({ length: 16 }, (_, index) => 0x90 + index)
      await failedStore.storeFailure({
        failure: {
          shareInstance: fixture.descriptor.shareInstance.slice(),
          directoryId: page.directoryId.slice(),
          directoryIdText: page.directoryIdText,
          attemptId,
          attemptIdText: 'attempt-cached-failure',
          code: 0x2002,
          kind: 'permission',
          retryable: false,
        },
        retryAtMilliseconds: null,
      })
      await expect(
        seedPreloadedRootPage(failedStore, fixture.descriptor, page),
      ).rejects.toMatchObject({ name: 'CatalogPageStoreError', kind: 'local-storage' })
      expect(failedStore.stages).toBe(0)
      expect(failedStore.aborts).toBe(0)
      await expect(failedStore.loadFailure(page.directoryIdText)).resolves.toBeDefined()
    } finally {
      failedStore.close()
    }
  })

  it('aborts staged state when AbortSignal cancels during preloaded root seeding', async () => {
    const fixture = catalogVectorFixture()
    const page = await decodePreloadedRootPage(fixture.descriptor, fixture.catalogPayload)
    const stageGate = deferred<void>()
    const store = new ObservedCatalogStore(stageGate.promise)
    const cancellation = new AbortController()

    const seeding = seedPreloadedRootPage(
      store,
      fixture.descriptor,
      page,
      cancellation.signal,
    )
    await store.staged.promise
    cancellation.abort(new DOMException('receiver left during preload', 'AbortError'))
    stageGate.resolve()

    await expect(seeding).rejects.toMatchObject({ name: 'AbortError' })
    expect(store.stages).toBe(1)
    expect(store.commits).toBe(0)
    expect(store.aborts).toBe(1)
    expect(await store.loadDirectory(fixture.descriptor.syntheticRootId)).toBeUndefined()
    store.close()
  })

  it('preserves primary storage and AbortError failures when rollback store.abort also rejects', async () => {
    const fixture = catalogVectorFixture()
    const page = await decodePreloadedRootPage(fixture.descriptor, fixture.catalogPayload)

    const budgetViolation = new CatalogPageStoreError('resource-limit', 'budget exhausted')
    const failingBudgetStore = new ObservedCatalogStore(undefined, budgetViolation)
    const abortError = new CatalogPageStoreError('local-storage', 'abort failed')
    vi.spyOn(failingBudgetStore, 'abort').mockRejectedValueOnce(abortError)

    const budgetCaught = await seedPreloadedRootPage(
      failingBudgetStore,
      fixture.descriptor,
      page,
    ).then(
      () => undefined,
      (cause: unknown) => cause,
    )
    expect(budgetCaught).toBe(budgetViolation)
    failingBudgetStore.close()

    const stageGate = deferred<void>()
    const cancellingStore = new ObservedCatalogStore(stageGate.promise)
    const cancelAbortSpy = vi
      .spyOn(cancellingStore, 'abort')
      .mockRejectedValueOnce(new CatalogPageStoreError('local-storage', 'store closed'))
    const cancellation = new AbortController()
    const abortReason = new DOMException('receiver left during preload', 'AbortError')

    const cancelledSeeding = seedPreloadedRootPage(
      cancellingStore,
      fixture.descriptor,
      page,
      cancellation.signal,
    )
    await cancellingStore.staged.promise
    cancellation.abort(abortReason)
    stageGate.resolve()

    await expect(cancelledSeeding).rejects.toBe(abortReason)
    expect(cancelAbortSpy).toHaveBeenCalledTimes(1)
    cancellingStore.close()
  })

  it('rejects a preloaded page whose identity does not match the share synthetic root', async () => {
    const fixture = catalogVectorFixture()
    const page = await decodePreloadedRootPage(fixture.descriptor, fixture.catalogPayload)
    const store = new ObservedCatalogStore()
    try {
      await expect(
        seedPreloadedRootPage(store, fixture.descriptor, {
          ...page,
          pageIndex: 1,
        }),
      ).rejects.toBeInstanceOf(TypeError)
      expect(store.stages).toBe(0)
    } finally {
      store.close()
    }
  })

  it('throws CatalogProtocolError rather than CborError for catalog-layer ordering invariants', () => {
    const outOfOrder = [
      { kind: 'file', id: signedCatalogIdentity(1), idText: 'id-1', name: 'z.txt', expectedSize: 1n },
      { kind: 'file', id: signedCatalogIdentity(2), idText: 'id-2', name: 'a.txt', expectedSize: 1n },
    ] as const
    let caught: unknown
    try {
      validateCatalogPageOrder(outOfOrder)
    } catch (error) {
      caught = error
    }
    expect(caught).toBeInstanceOf(CatalogProtocolError)
    expect(caught).toBeInstanceOf(ProtocolViolationError)
    expect(caught).not.toBeInstanceOf(CborError)
  })
})

describe('v2 catalog multi-page pipelining', () => {
  it('pipelines pages 1..N-1 within the bounded window and commits out-of-order responses', async () => {
    const fixture = createSignedCatalogFixture()
    const directoryId = signedCatalogIdentity(0x61)
    const generation = signedCatalogIdentity(0x71)
    const pageCount = 8
    const sealedPages = await buildSealedPages(fixture, directoryId, generation, pageCount)

    let active = 0
    let peak = 0
    const firstWaveStarted = deferred<void>()
    const firstWaveGates = new Map<number, ReturnType<typeof deferred<void>>>()
    let waveCount = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request) => {
          active += 1
          peak = Math.max(peak, active)
          try {
            if (request.pageIndex >= 1 && request.pageIndex <= 3) {
              const gate = deferred<void>()
              firstWaveGates.set(request.pageIndex, gate)
              waveCount += 1
              if (waveCount === 3) firstWaveStarted.resolve()
              await gate.promise
            }
            return sealedPages[request.pageIndex]!.object
          } finally {
            active -= 1
          }
        },
      },
      store: new MemoryCatalogPageStore(),
    })

    try {
      const loading = client.loadDirectory(directoryId)
      await firstWaveStarted.promise
      expect(peak).toBe(3)

      // Deliver wave 1 in reverse order to prove strict sequential validation.
      for (const index of [3, 2, 1]) {
        firstWaveGates.get(index)!.resolve()
      }

      const committed = await loading
      expect(committed.pageCount).toBe(pageCount)
      expect(committed.entryCount).toBe(pageCount)
      expect(peak).toBe(3)
      const names: string[] = []
      for await (const entry of client.entries(committed)) {
        names.push(entry.name)
      }
      expect(names).toEqual(Array.from({ length: pageCount }, (_, i) => `item-${String(i).padStart(3, '0')}.bin`))
    } finally {
      client.close()
      fixture.close()
    }
  })

  it.each(['broken-previous', 'mismatched-page-count'] as const)(
    'aborts and drains sibling fetches before reporting %s once as a protocol failure',
    async (mode) => {
      const fixture = createSignedCatalogFixture()
      const directoryId = signedCatalogIdentity(0x62)
      const generation = signedCatalogIdentity(0x72)
      const pageCount = 6
      const sealedPages = await buildSealedPages(fixture, directoryId, generation, pageCount)
      const badPage1 = await fixture.sealPage({
        directoryId,
        generation,
        pageIndex: 1,
        pageCount: mode === 'mismatched-page-count' ? pageCount + 1 : pageCount,
        previousCommitment: mode === 'broken-previous'
          ? new Uint8Array(32).fill(0xee)
          : sealedPages[0]!.commitment,
        entries: [{ kind: 'file', id: signedCatalogIdentity(0xa1), name: 'item-001.bin' }],
      })

      const siblingsStarted = deferred<void>()
      const releasePage1 = deferred<void>()
      let startedSiblings = 0
      let abortedSiblings = 0
      const protocolFailures: unknown[] = []
      const store = new ObservedCatalogStore()

      const client = new CatalogClient({
        descriptor: fixture.descriptor,
        maximumConcurrentLoads: 4,
        operations: {
          fetchPage: async (request, signal) => {
            if (request.pageIndex === 0) return sealedPages[0]!.object
            if (request.pageIndex === 1) {
              await releasePage1.promise
              return badPage1.object
            }
            startedSiblings += 1
            if (startedSiblings === 2) siblingsStarted.resolve()
            return await new Promise<Uint8Array>((_resolve, reject) => {
              signal.addEventListener('abort', () => {
                abortedSiblings += 1
                reject(signal.reason ?? new DOMException('aborted', 'AbortError'))
              }, { once: true })
            })
          },
          failProtocol: async (reason) => {
            protocolFailures.push(reason)
          },
        },
        store,
      })

      try {
        const loading = client.loadDirectory(directoryId)
        await siblingsStarted.promise
        releasePage1.resolve()
        await expect(loading).rejects.toBeInstanceOf(CatalogClientError)
        expect(abortedSiblings).toBe(2)
        expect(protocolFailures).toHaveLength(1)
        expect(store.aborts).toBe(1)
        expect(store.commits).toBe(0)
      } finally {
        client.close()
        fixture.close()
      }
    },
  )

  it('keeps storage open until late pipelined fetches settle on client close', async () => {
    const fixture = createSignedCatalogFixture()
    const directoryId = signedCatalogIdentity(0x63)
    const generation = signedCatalogIdentity(0x73)
    const sealedPages = await buildSealedPages(fixture, directoryId, generation, 5)
    const allStarted = deferred<void>()
    const lateFetches = new Map<number, ReturnType<typeof deferred<Uint8Array<ArrayBuffer>>>>()
    const store = new ObservedCatalogStore()

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request) => {
          if (request.pageIndex === 0) return sealedPages[0]!.object
          const gate = deferred<Uint8Array<ArrayBuffer>>()
          lateFetches.set(request.pageIndex, gate)
          if (lateFetches.size === 3) allStarted.resolve()
          return gate.promise
        },
      },
      store,
    })

    const loading = client.loadDirectory(directoryId)
    await allStarted.promise
    client.close()
    expect(store.closes).toBe(0)

    for (const [index, gate] of lateFetches) {
      gate.resolve(sealedPages[index]!.object)
    }
    await expect(loading).rejects.toMatchObject({ name: 'AbortError' })
    await store.closed.promise
    expect(store.aborts).toBe(1)
    expect(store.commits).toBe(0)
    fixture.close()
  })

  it('shares the concurrency pool across directories without starving a concurrent page 0 load', async () => {
    const fixture = createSignedCatalogFixture()
    const wideDir = signedCatalogIdentity(0x64)
    const fastDir = signedCatalogIdentity(0x65)
    const widePages = await buildSealedPages(fixture, wideDir, signedCatalogIdentity(0x74), 8)
    const fastPages = await buildSealedPages(fixture, fastDir, signedCatalogIdentity(0x75), 1, 0xb0)

    const wideSaturated = deferred<void>()
    const releaseWide = deferred<void>()
    let wideInFlight = 0
    let totalInFlight = 0
    let peakTotal = 0

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request) => {
          totalInFlight += 1
          peakTotal = Math.max(peakTotal, totalInFlight)
          try {
            if (request.directoryId[0] === fastDir[0]) {
              return fastPages[0]!.object
            }
            if (request.pageIndex >= 1 && request.pageIndex <= 3) {
              wideInFlight += 1
              if (wideInFlight === 3) wideSaturated.resolve()
              await releaseWide.promise
            }
            return widePages[request.pageIndex]!.object
          } finally {
            totalInFlight -= 1
          }
        },
      },
      store: new MemoryCatalogPageStore(),
    })

    try {
      const wideLoad = client.loadDirectory(wideDir)
      await wideSaturated.promise

      const fastCommitted = await client.loadDirectory(fastDir)
      expect(fastCommitted.pageCount).toBe(1)
      expect(peakTotal).toBeLessThanOrEqual(4)

      releaseWide.resolve()
      const wideCommitted = await wideLoad
      expect(wideCommitted.pageCount).toBe(8)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('does not dispatch pages beyond an already-failed page', async () => {
    const fixture = createSignedCatalogFixture()
    const directoryId = signedCatalogIdentity(0x66)
    const generation = signedCatalogIdentity(0x76)
    const sealedPages = await buildSealedPages(fixture, directoryId, generation, 8)
    const releasePage1 = deferred<void>()
    const page2Failed = deferred<void>()
    const dispatched: number[] = []
    const boom = new Error('page 2 failed')

    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      maximumConcurrentLoads: 4,
      operations: {
        fetchPage: async (request, signal) => {
          dispatched.push(request.pageIndex)
          if (request.pageIndex === 0) return sealedPages[0]!.object
          if (request.pageIndex === 1) {
            await releasePage1.promise
            return sealedPages[1]!.object
          }
          if (request.pageIndex === 2) {
            page2Failed.resolve()
            throw boom
          }
          return await new Promise<Uint8Array>((_resolve, reject) => {
            signal.addEventListener('abort', () => {
              reject(signal.reason ?? new DOMException('aborted', 'AbortError'))
            }, { once: true })
          })
        },
      },
      store: new MemoryCatalogPageStore(),
    })

    try {
      const loading = client.loadDirectory(directoryId)
      await page2Failed.promise
      releasePage1.resolve()
      await expect(loading).rejects.toBe(boom)
      expect(dispatched.filter((index) => index >= 4)).toEqual([])
    } finally {
      client.close()
      fixture.close()
    }
  })
})

async function buildSealedPages(
  fixture: ReturnType<typeof createSignedCatalogFixture>,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
  nodeBase = 0x80,
) {
  const result = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      entries: [{
        kind: 'file',
        id: signedCatalogIdentity(nodeBase + pageIndex),
        name: `item-${String(pageIndex).padStart(3, '0')}.bin`,
      }],
    })
    result.push(sealed)
    previousCommitment = sealed.commitment
  }
  return result
}

function catalogVectorFixture(): {
  readonly descriptor: ShareDescriptor

  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly catalogPayload: Uint8Array<ArrayBuffer>
} {
  const identity = loadVectorFile(
    new URL('../../../core/testvectors/v2-identity.json', import.meta.url),
  ).cases[0] as IdentityVector
  const catalogPayload = contentPayload('catalog-page')
  const directoryId = Uint8Array.from({ length: 16 }, (_, index) => 0x50 + index)
  return Object.freeze({
    descriptor: Object.freeze({
      wireVersion: 2,
      suite: 2,
      shareInstance: bytes(identity.shareInstanceB64),
      shareInstanceId: 'vector-share',
      syntheticRoot: directoryId,
      syntheticRootId: 'vector-root',
      chunkSize: 1 << 20,
      capabilities: 0n,
      sender: createEd25519Verifier(bytes(identity.senderPublicKeyB64)),
      createdAtSeconds: 1n,
      pathPolicy: PATH_POLICY,
    }),

    directoryId,
    catalogPayload,
  })
}

class ObservedCatalogStore implements CatalogPageStore {
  readonly #inner = new MemoryCatalogPageStore()
  readonly #stageGate: Promise<void> | undefined
  readonly #stageFailure: unknown
  readonly #afterCommit: (() => void) | undefined
  readonly staged = deferred<void>()
  readonly aborted = deferred<void>()
  readonly closed = deferred<void>()
  stages = 0
  commits = 0
  aborts = 0
  closes = 0

  constructor(stageGate?: Promise<void>, stageFailure?: unknown, afterCommit?: () => void) {
    this.#stageGate = stageGate
    this.#stageFailure = stageFailure
    this.#afterCommit = afterCommit
  }

  loadDirectory(directoryIdText: string): Promise<CommittedDirectory | undefined> {
    return this.#inner.loadDirectory(directoryIdText)
  }

  loadFailure(directoryIdText: string) {
    return this.#inner.loadFailure(directoryIdText)
  }

  loadPage(directory: CommittedDirectory, pageIndex: number): Promise<CatalogPage | undefined> {
    return this.#inner.loadPage(directory, pageIndex)
  }

  begin(directoryIdText: string): Promise<void> {
    return this.#inner.begin(directoryIdText)
  }

  async stage(page: CatalogPage): Promise<void> {
    this.stages += 1
    if (this.#stageFailure !== undefined) throw this.#stageFailure
    await this.#inner.stage(page)
    this.staged.resolve()
    await this.#stageGate
  }

  async commit(directory: CommittedDirectory): Promise<void> {
    this.commits += 1
    await this.#inner.commit(directory)
    this.#afterCommit?.()
  }

  storeFailure(cached: Parameters<CatalogPageStore['storeFailure']>[0]): Promise<void> {
    return this.#inner.storeFailure(cached)
  }

  async abort(directoryIdText: string): Promise<void> {
    this.aborts += 1
    await this.#inner.abort(directoryIdText)
    this.aborted.resolve()
  }

  close(): void {
    this.closes += 1
    this.#inner.close()
    this.closed.resolve()
  }
}

function deferred<T>(): {
  readonly promise: Promise<T>
  resolve(value: T): void
} {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((complete) => { resolve = complete })
  return { promise, resolve }
}
