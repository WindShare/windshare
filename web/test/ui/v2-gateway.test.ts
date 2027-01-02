import { encode, rfc8949EncodeOptions } from 'cborg'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const captured = vi.hoisted(() => ({
  sessionOptions: [] as Array<Record<string, unknown>>,
  factoryOptions: [] as Array<Record<string, unknown>>,
  supervisorOptions: [] as Array<Record<string, unknown>>,
  catalogOptions: [] as Array<Record<string, unknown>>,
  onConnect: undefined as ((options: Record<string, unknown>) => Promise<unknown>) | undefined,
  relayCloses: 0,
  sessionCloses: 0,
  dialCalls: 0,
}))

const copyForJoin = async () => ({
  suite: 2 as const,
  shareId: 'share',
  shareIdRaw: new Uint8Array(12),
  pkHash: new Uint8Array(32),
  readSecret: new Uint8Array(32),
  relays: ['http://relay.test'],
  nodeAliases: [],
})

vi.mock('../../src/crypto/bytes', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../src/crypto/bytes')>()
  return {
    ...actual,
    encodeBase64Url: vi.fn(actual.encodeBase64Url),
  }
})

vi.mock('../../src/catalog/records', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../src/catalog/records')>()
  return {
    ...actual,
    openShareDescriptor: vi.fn(async () => ({
      shareInstanceId: 'share-instance',
      syntheticRoot: new Uint8Array(16),
      syntheticRootId: 'root',
    })),
  }
})

vi.mock('../../src/catalog/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../src/catalog/client')>()
  return {
    ...actual,
    CatalogClient: class {
      constructor(options: Record<string, unknown>) {
        captured.catalogOptions.push(options)
      }

      close(): void {}
    },
  }
})

vi.mock('../../src/transport/relay/receiver', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../src/transport/relay/receiver')>()
  return {
    ...actual,
    dialRelayReceiver: vi.fn(async () => {
      captured.dialCalls += 1
      return {
        channel: { unavailable: new AbortController().signal },
        descriptorObject: new Uint8Array([1]),
        close: async () => { captured.relayCloses += 1 },
      }
    }),
  }
})

vi.mock('../../src/session/runtime', () => ({
  ReceiverSessionRuntime: class {
    static async connect(options: Record<string, unknown>) {
      captured.sessionOptions.push(options)
      const preloadedRoot = await captured.onConnect?.(options)
      return {
        session: {
          initialLaneId: 7,
          close: async () => { captured.sessionCloses += 1 },
        },
        preloadedRoot,
      }
    }
  },
}))

vi.mock('../../src/receiver/session-factory', () => ({
  BrowserSessionFactory: class {
    constructor(options: Record<string, unknown>) {
      captured.factoryOptions.push(options)
    }

    close(): void {}
  },
}))

vi.mock('../../src/receiver/supervisor', () => ({
  ReceiverReconnectSupervisor: class {
    readonly catalogOperations = {}

    constructor(options: Record<string, unknown>) {
      captured.supervisorOptions.push(options)
    }

    async close(): Promise<void> {}
  },
}))

import { encodeBase64Url } from '../../src/crypto/bytes'
import release from '../../../deploy/network/release.json'
import expiredSeed from '../../../deploy/network/history/g0000000000000001-s0000000000000003.json'
import freshDirectory from '../../../deploy/network/history/g0000000000000001-s0000000000000004.json'
import { BuiltinNetwork } from '../../src/application/network/builtin'
import { MemoryDirectoryCache } from '../../src/network/directory-cache'
import { verifyDirectory } from '../../src/network/contracts/node-directory'
import { ICE_PREPARATION_BUDGET_MS, PeerProfilePlanner } from '../../src/connectivity/peer-set/profile-planner'
import type { PeerRecoveryDependencies } from '../../src/connectivity/peer-set/contract'
import { defaultICEEndpointPool } from '../../src/connectivity/ice-policy/defaults'
import { resolveLinkRelays } from '../../src/application/network/resolve'
import { MemoryCatalogPageStore, type CommittedDirectory } from '../../src/catalog/page-store'
import { openShareDescriptor, type CatalogPage, type ShareDescriptor } from '../../src/catalog/records'
import { planArtifactOffers } from '../../src/output/backends/contract'
import type { RequestedReceiverRootPreload } from '../../src/session/runtime'
import { joinFailure } from '../../src/ui/controller/failures'
import {
  BrowseNavigationError,
  BrowserReceiverGateway,
  JoinedBrowserShare,
  type BrowseDirectory,
} from '../../src/application/browser-share/gateway'

describe('v2 browser gateway connectivity injection', () => {
  beforeEach(() => {
    captured.sessionOptions.length = 0
    captured.factoryOptions.length = 0
    captured.supervisorOptions.length = 0
    captured.catalogOptions.length = 0
    captured.onConnect = undefined
    captured.relayCloses = 0
    captured.sessionCloses = 0
    captured.dialCalls = 0
    vi.mocked(openShareDescriptor).mockResolvedValue({
      shareInstanceId: 'share-instance',
      syntheticRoot: new Uint8Array(16),
      syntheticRootId: 'root',
    } as unknown as ShareDescriptor)
  })

  it('erases a cancelled join key even while session setup is still waiting', async () => {
    const capability = await copyForJoin()
    capability.readSecret.fill(7)
    const controller = new AbortController()
    let resume!: () => void
    const started = new Promise<void>(resolve => {
      captured.onConnect = () => new Promise<void>(finish => {
        resume = finish
        resolve()
      })
    })
    const gateway = new BrowserReceiverGateway({ policy: 'relay-only' })
    const joining = gateway.join(async () => capability, controller.signal)
    await started
    controller.abort()
    expect(capability.readSecret.some(Boolean)).toBe(false)
    resume()
    await expect(joining).rejects.toThrow()
  })

  it('forwards lazy protocol and connectivity traces through every generation boundary', async () => {
    const offersFactory = () => ({ offer: vi.fn() }) as never
    const nativePeerUsable = () => true
    const protocolTrace = { current: vi.fn() }
    const connectivityTrace = { current: vi.fn() }
    const onBlockDispatched = vi.fn()
    const onBlockFetched = vi.fn()
    const onContentLaneAdmitted = vi.fn()
    const onContentLaneDetached = vi.fn()
    const gateway = new BrowserReceiverGateway({
      network: {
        resolve: capability => resolveLinkRelays(capability),
        iceEndpoints: defaultICEEndpointPool,
      },
      offersFactory,
      nativePeerUsable,
      protocolTrace,
      connectivityTrace,
      onBlockDispatched,
      onBlockFetched,
      onContentLaneAdmitted,
      onContentLaneDetached,
    })

    const onState = vi.fn()
    const joined = await gateway.join(
      copyForJoin,
      undefined,
      { onState },
    )
    const options = captured.supervisorOptions.at(-1)

    expect(onState).toHaveBeenCalledWith({ publicShareId: 'share', join: { kind: 'connecting', mode: 'initial' } })
    expect(joined.publicShareId).toBe('share')
    expect(joined.recoveryIdentity).toBe(['share', encodeBase64Url(new Uint8Array(32)), 'share-instance'].join('.'))
    expect(options?.offersFactory).toBe(offersFactory)
    expect(options?.nativePeerUsable).toBe(nativePeerUsable)
    expect(options?.connectivityTrace).toBe(connectivityTrace)
    expect(captured.sessionOptions.at(-1)?.protocolTrace).toBe(protocolTrace)
    expect(captured.sessionOptions.at(-1)?.rootPreload).toMatchObject({ mode: 'request' })
    expect(
      typeof (captured.sessionOptions.at(-1)?.rootPreload as { readonly decode?: unknown } | undefined)?.decode,
    ).toBe('function')
    expect(captured.factoryOptions.at(-1)?.protocolTrace).toBe(protocolTrace)
    expect(options?.onBlockDispatched).toBe(onBlockDispatched)
    expect(options?.onBlockFetched).toBe(onBlockFetched)
    expect(options?.onContentLaneAdmitted).toBe(onContentLaneAdmitted)
    expect(options?.onContentLaneDetached).toBe(onContentLaneDetached)
    expect(captured.catalogOptions.at(-1)?.store).toBeInstanceOf(MemoryCatalogPageStore)
    await joined.close()
  })

  it('overlaps local ICE verification with a URL-only relay join and selects signed STUN without waiting for mirrors', async () => {
    const seed = await verifyDirectory(JSON.stringify(release.snapshot), release.network, release.roots)
    const cache = new MemoryDirectoryCache()
    let releaseCache!: () => void
    const pending = new Promise<void>(resolve => { releaseCache = resolve })
    const load = vi.spyOn(cache, 'load').mockImplementation(async () => { await pending; return undefined })
    const fetch = vi.fn<typeof globalThis.fetch>((_, init) => new Promise((_, reject) => {
      init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true })
    }))
    const network = new BuiltinNetwork(undefined, { directory: { cache, fetch, now: () => seed.notBefore } })
    const gateway = new BrowserReceiverGateway({ network })
    try {
      const joined = await gateway.join(copyForJoin)
      expect(load).toHaveBeenCalledOnce()
      expect(fetch).not.toHaveBeenCalled()
      const peer = captured.supervisorOptions.at(-1)?.peerRecovery as PeerRecoveryDependencies
      const planner = new PeerProfilePlanner(peer.endpoints)
      releaseCache()
      // Use a deterministic clock so slow CI cannot turn the local verification into a timeout.
      const clock = { now: () => 0, sleep: () => new Promise<void>(() => {}) }
      const prepared = await planner.prepare(clock, new AbortController().signal, ICE_PREPARATION_BUDGET_MS)
      expect(prepared).toBe('ready')
      const signed = seed.nodes.flatMap(node => node.stun.map(target => target.url))
      expect(signed).toContain(planner.select(1, 1, 0).urls[0])
      expect(fetch).toHaveBeenCalledOnce()
      await joined.close()
    } finally { network.close() }
  })

  it('uses a mirror update received during a URL-only handshake when the local directory has expired', async () => {
    const verify = (seed: unknown) => verifyDirectory(JSON.stringify(seed), release.network, release.roots)
    const [old, fresh] = await Promise.all([verify(expiredSeed), verify(freshDirectory)])
    const now = old.trustedUntil
    expect(fresh.trustedUntil).toBeGreaterThan(now)
    let accepted!: () => void
    const updated = new Promise<void>(resolve => { accepted = resolve })
    const fetch = vi.fn(async () => new Response(JSON.stringify(freshDirectory)))
    const network = new BuiltinNetwork(event => {
      if (event.transition === 'accepted') accepted()
    }, {
      release: { ...release, snapshot: expiredSeed },
      directory: { cache: new MemoryDirectoryCache(), fetch, now: () => now },
    })
    // Hold the handshake until the mirror commits, without relying on real network or timer ordering.
    captured.onConnect = () => updated
    try {
      const gateway = new BrowserReceiverGateway({ network })
      const joined = await gateway.join(copyForJoin)
      const peer = captured.supervisorOptions.at(-1)?.peerRecovery as PeerRecoveryDependencies
      const planner = new PeerProfilePlanner(peer.endpoints)
      expect(fresh.nodes.flatMap(node => node.stun.map(target => target.url))).toContain(planner.select(1, 1, 0).urls[0])
      expect(fetch).toHaveBeenCalledOnce()
      await joined.close()
    } finally { network.close() }
  })

  it('skips built-in ICE preparation for relay-only and caller-supplied endpoints', async () => {
    const network = { resolve: resolveLinkRelays, iceEndpoints: vi.fn(defaultICEEndpointPool) }
    for (const options of [{ policy: 'relay-only' as const }, { peerRecovery: { endpoints: defaultICEEndpointPool() } }]) {
      const gateway = new BrowserReceiverGateway({ network, ...options })
      const joined = await gateway.join(copyForJoin)
      await joined.close()
    }
    expect(network.iceEndpoints).not.toHaveBeenCalled()
  })

  it('uses an injected catalog store factory for initial root preload and CatalogClient ownership', async () => {
    const customStore = new MemoryCatalogPageStore()
    const createCatalogStore = vi.fn(() => customStore)
    const gateway = new BrowserReceiverGateway({
      network: {
        resolve: capability => resolveLinkRelays(capability),
        iceEndpoints: defaultICEEndpointPool,
      },
      createCatalogStore,
    })

    const joined = await gateway.join(
      copyForJoin,
    )

    expect(createCatalogStore).toHaveBeenCalledOnce()
    expect(captured.catalogOptions.at(-1)?.store).toBe(customStore)
    expect(captured.sessionOptions.at(-1)?.rootPreload).toMatchObject({ mode: 'request' })
    expect(
      typeof (captured.sessionOptions.at(-1)?.rootPreload as { readonly decode?: unknown } | undefined)?.decode,
    ).toBe('function')
    await joined.close()
  })

  it('creates and seeds the catalog store once after winning a multi-relay race and fails fast on local budget errors', async () => {
    const shareInstance = identity(0x21)
    const syntheticRoot = identity(0x22)
    const syntheticRootId = encodeBase64Url(syntheticRoot)
    const validPreload = Uint8Array.from(encode(new Map<number, unknown>([
      [0, 1],
      [1, shareInstance],
      [2, syntheticRoot],
      [3, identity(0x23)],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [7, [
        [2, identity(0x24), 'alpha.txt', 10, 1700000100, 0, 1],
        [2, identity(0x25), 'beta.txt', 20, 1700000100, 0, 1],
      ]],
      [8, 0],
    ]), rfc8949EncodeOptions))
    const descriptor = {
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot,
      syntheticRootId,
    } as unknown as ShareDescriptor

    // Multi-relay race: even when two relays race concurrently, createCatalogStore is
    // invoked only once after the winning handshake settles and receives the preloaded root.
    vi.mocked(openShareDescriptor).mockResolvedValue(descriptor)
    let connectAttempt = 0
    captured.onConnect = async (options) => {
      connectAttempt += 1
      if (connectAttempt === 1) throw new Error('first relay stalled')
      const preload = options.rootPreload as RequestedReceiverRootPreload
      const outcome = await preload.decode(validPreload.slice(), new AbortController().signal)
      expect(outcome.status).toBe('admitted')
      return outcome.status === 'admitted' ? outcome.value : undefined
    }
    const customStore = new MemoryCatalogPageStore()
    const createCatalogStore = vi.fn(() => customStore)
    const racingGateway = new BrowserReceiverGateway({
      relayBases: ['https://relay-a.test', 'https://relay-b.test'],
      createCatalogStore,
    })

    const joined = await racingGateway.join(
      copyForJoin,
    )
    expect(createCatalogStore).toHaveBeenCalledOnce()
    const seeded = customStore.loadDirectory(syntheticRootId)
    expect(seeded?.entryCount).toBe(2)
    await joined.close()

    // Local catalog budget failure during post-join seeding fails immediately (no relay
    // retry loop), closes the store/session/relay, and maps cleanly to browserCatalogLimit.
    captured.dialCalls = 0
    captured.relayCloses = 0
    captured.sessionCloses = 0
    captured.onConnect = async (options) => {
      const preload = options.rootPreload as RequestedReceiverRootPreload
      const outcome = await preload.decode(validPreload.slice(), new AbortController().signal)
      expect(outcome.status).toBe('admitted')
      return outcome.status === 'admitted' ? outcome.value : undefined
    }
    const tinyStore = new MemoryCatalogPageStore({ maxEntries: 1, maxMetadataBytes: 1024 })
    const tinyStoreClose = vi.spyOn(tinyStore, 'close')
    const constrainedGateway = new BrowserReceiverGateway({
      relayBases: ['https://relay-only.test'],
      createCatalogStore: () => tinyStore,
    })

    const failure: unknown = await constrainedGateway.join(
      copyForJoin,
    ).catch((cause: unknown) => cause)

    expect(captured.dialCalls).toBe(1)
    expect(failure).toMatchObject({ name: 'CatalogPageStoreError', kind: 'resource-limit' })
    expect(joinFailure(failure, 'budget exceeded')).toEqual({
      kind: 'browserCatalogLimit',
      detail: 'budget exceeded',
    })
    expect(tinyStoreClose).toHaveBeenCalledOnce()
    expect(captured.sessionCloses).toBe(1)
    expect(captured.relayCloses).toBe(1)
  })
})

describe('v2 joined-share path admission', () => {
  const joined = new JoinedBrowserShare({
    descriptor: {
      syntheticRoot: identity(1),
      syntheticRootId: 'root',
    } as never,
    supervisor: {} as never,
    catalog: {} as never,
    publicShareId: 'path-admission',
    senderKeyHash: new Uint8Array(32),
  })

  it('rejects synthetic-root and ancestor identity cycles before constructing a child route', () => {
    const parent = browseDirectory('parent', ['Parent'], ['root', 'parent'])
    expect(() => joined.childDirectory(parent, directoryEntry('root', 'root-loop')))
      .toThrow(BrowseNavigationError)
    expect(() => joined.childDirectory(parent, directoryEntry('parent', 'parent-loop')))
      .toThrow(BrowseNavigationError)
  })

  it('applies the shared 256-component and 32-KiB prospective path admission', () => {
    const deepPath = Array.from({ length: 256 }, (_unused, index) => `depth-${index}`)
    const deepParent = browseDirectory(
      'deep-parent',
      deepPath,
      ['root', ...deepPath.map((_name, index) => `depth-id-${index}`)],
    )
    expect(() => joined.childDirectory(deepParent, directoryEntry('too-deep', 'child')))
      .toThrow(BrowseNavigationError)

    const maximumParentPath = Array.from({ length: 128 }, () => 'a'.repeat(255))
    const byteParent = browseDirectory(
      'byte-parent',
      maximumParentPath,
      ['root', ...maximumParentPath.map((_name, index) => `byte-id-${index}`)],
    )
    expect(() => joined.childDirectory(byteParent, directoryEntry('too-large', 'b')))
      .toThrow(BrowseNavigationError)
  })
})

describe('v2 joined-share projection authority', () => {
  it('forwards ProtocolSession generation subscriptions without synthesizing an initial event', () => {
    const unsubscribe = vi.fn()
    const subscribeProtocolGeneration = vi.fn(() => unsubscribe)
    const joined = new JoinedBrowserShare({
      descriptor: {} as never,
      supervisor: { subscribeProtocolGeneration } as never,
      catalog: {} as never,
      publicShareId: 'generation-subscription',
      senderKeyHash: new Uint8Array(32),
    })
    const listener = vi.fn()

    const release = joined.subscribeProtocolGeneration(listener)

    expect(subscribeProtocolGeneration).toHaveBeenCalledOnce()
    expect(subscribeProtocolGeneration).toHaveBeenCalledWith(listener)
    expect(listener).not.toHaveBeenCalled()
    release()
    expect(unsubscribe).toHaveBeenCalledOnce()
  })

  it('preserves the sole shared folder identity and recommends its single-object OPFS ZIP', async () => {
    const fixture = projectionCatalogFixture()
    const supervisor = { protocolSessionId: 'session-1' }
    const joined = new JoinedBrowserShare({
      descriptor: {
        shareInstance: fixture.shareInstance,
        shareInstanceId: fixture.shareInstanceId,
        syntheticRoot: fixture.syntheticRoot,
        syntheticRootId: fixture.syntheticRootId,
      } as never,
      supervisor: supervisor as never,
      catalog: fixture.catalog as never,
      publicShareId: 'share-wide-projection',
      senderKeyHash: new Uint8Array(32),
    })
    const shape = await joined.inspectSelection(joined.selection.snapshot(), new AbortController().signal)
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'shared',
      rootPath: ['shared'],
      knownFileCount: 0,
      knownDirectoryCount: 1,
      knownPathBytes: 6,
      knownBytes: 0n,
      complete: false,
    })
    const offered = planArtifactOffers({
      epoch: 1n,
      selectionKey: 'selection-key',
      shape,
      capabilities: {
        indexedDb: true,
        directoryPicker: 'unavailable',
        opfs: true,
        portable: true,
        availableStorageBytes: 100n * 1024n * 1024n,
      },
    })
    if (offered.kind !== 'ready') throw new Error('share-wide ZIP was not offered')
    expect(offered.primary).toMatchObject({
      suggestedName: 'shared.zip',
      backend: 'opfs',
      artifactKind: 'zip-archive',
      resumeSupport: 'continuous',
    })
  })
})

function projectionCatalogFixture() {
  const shareInstance = identity(10)
  const syntheticRoot = identity(11)
  const childDirectory = identity(12)
  const file = identity(13)
  const root = committedCatalogGeneration({
    shareInstance,
    directoryId: syntheticRoot,
    generation: identity(20),
    commitmentSeed: 30,
    entries: Object.freeze([{
      kind: 'directory' as const,
      id: childDirectory,
      idText: encodeBase64Url(childDirectory),
      name: 'shared',
    }]),
  })
  const child = committedCatalogGeneration({
    shareInstance,
    directoryId: childDirectory,
    generation: identity(21),
    commitmentSeed: 31,
    entries: Object.freeze([{
      kind: 'file' as const,
      id: file,
      idText: encodeBase64Url(file),
      name: 'report.txt',
      expectedSize: 68n,
    }]),
  })
  const generations = new Map([
    [root.committed.directoryIdText, root],
    [child.committed.directoryIdText, child],
  ])
  const catalog = Object.freeze({
    loadDirectory: async (directoryId: Uint8Array<ArrayBuffer>) => {
      const generation = generations.get(encodeBase64Url(directoryId))
      if (generation === undefined) throw new Error('unexpected projection directory')
      return generation.committed
    },
    page: async (committed: CommittedDirectory) => {
      const generation = generations.get(committed.directoryIdText)
      if (generation === undefined) throw new Error('unexpected committed projection generation')
      return generation.page
    },
    browsePage: async (directoryId: Uint8Array<ArrayBuffer>) => {
      const generation = generations.get(encodeBase64Url(directoryId))
      if (generation === undefined) throw new Error('unexpected projection directory')
      return generation.page
    },
    scanDirectoryUnordered: async (
      directoryId: Uint8Array<ArrayBuffer>,
      onPage: (page: CatalogPage) => 'continue' | 'stop',
    ) => {
      const generation = generations.get(encodeBase64Url(directoryId))
      if (generation === undefined) throw new Error('unexpected projection directory')
      onPage(generation.page)
    },
  })
  return Object.freeze({
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    syntheticRoot,
    syntheticRootId: encodeBase64Url(syntheticRoot),
    catalog,
  })
}

function committedCatalogGeneration(input: {
  readonly shareInstance: Uint8Array<ArrayBuffer>
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly generation: Uint8Array<ArrayBuffer>
  readonly commitmentSeed: number
  readonly entries: CatalogPage['entries']
}): Readonly<{ committed: CommittedDirectory; page: CatalogPage }> {
  const terminalCommitment = commitment(input.commitmentSeed)
  const directoryIdText = encodeBase64Url(input.directoryId)
  const generationText = encodeBase64Url(input.generation)
  const page: CatalogPage = Object.freeze({
    shareInstance: input.shareInstance,
    directoryId: input.directoryId,
    directoryIdText,
    generation: input.generation,
    generationText,
    pageIndex: 0,
    pageCount: 1,
    terminal: true,
    previousCommitment: new Uint8Array(32),
    entries: input.entries,
    omittedCount: 0n,
    objectCommitment: terminalCommitment,
    encodedBytes: 128,
  })
  return Object.freeze({
    committed: Object.freeze({
      directoryIdText,
      generationText,
      directoryId: input.directoryId,
      generation: input.generation,
      pageCount: 1,
      entryCount: input.entries.length,
      omittedCount: 0n,
      terminalCommitment,
    }),
    page,
  })
}

function commitment(seed: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(32)
  value[0] = seed
  value[value.length - 1] = seed ^ 0xff
  return value
}

function browseDirectory(
  idText: string,
  path: readonly string[],
  ancestry: readonly string[],
): BrowseDirectory {
  return Object.freeze({
    id: identity(2),
    idText,
    path: Object.freeze([...path]),
    ancestry: Object.freeze([...ancestry]),
  })
}

function directoryEntry(idText: string, name: string) {
  return Object.freeze({ kind: 'directory' as const, id: identity(3), idText, name })
}

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}
