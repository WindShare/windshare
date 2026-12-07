import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
  type CatalogOperationClient,
  type CatalogScanPageVisitor,
} from '../../src/catalog/client'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
  type CommittedDirectory,
} from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../../src/catalog/records'
import {
  frozenSelectionPolicy,
  SelectionPolicy,
  type FrozenSelectionPolicy,
} from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import {
  discoverSelection,
  type DiscoveredItem,
  type DiscoveryCatalog,
  type MissingSelectionTarget,
} from '../../src/transfer/discovery'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogEntryInput,
  type SignedCatalogFixture,
} from '../catalog/signed-catalog-fixture'

function makeNodeId(group: number, index: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(16)
  bytes[0] = (group & 0xff) || 1
  bytes[1] = index & 0xff
  bytes[2] = (index >> 8) & 0xff
  bytes[15] = 1
  return bytes
}

async function sealPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageEntries: readonly (readonly SignedCatalogEntryInput[])[],
): Promise<readonly SealedCatalogPage[]> {
  const sealed: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageEntries.length; pageIndex += 1) {
    const page = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount: pageEntries.length,
      previousCommitment,
      entries: pageEntries[pageIndex]!,
    })
    sealed.push(page)
    previousCommitment = page.commitment
  }
  return sealed
}

function makeWireOperations(
  sealedByDir: ReadonlyMap<string, readonly SealedCatalogPage[]>,
  fetchedWirePages: string[],
  protocolFailures?: unknown[],
): CatalogOperationClient {
  return {
    fetchPage: async (request) => {
      const dirIdText = encodeBase64Url(request.directoryId)
      fetchedWirePages.push(`${dirIdText}#${request.pageIndex}`)
      const page = sealedByDir.get(dirIdText)?.[request.pageIndex]
      if (page === undefined) {
        throw new Error(`Unexpected wire page request ${dirIdText}#${request.pageIndex}`)
      }
      return page.object.slice()
    },
    ...(protocolFailures === undefined
      ? {}
      : {
          failProtocol: async (reason: unknown) => {
            protocolFailures.push(reason)
          },
        }),
  }
}

function makeMockFailProtocol(recorded?: CatalogProtocolError[]): DiscoveryCatalog['failProtocol'] {
  return async (reason) => {
    recorded?.push(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }
}

async function collectDiscovery(
  descriptor: ShareDescriptor,
  catalog: DiscoveryCatalog,
  selection: FrozenSelectionPolicy,
  rootPath: readonly string[] = [],
  signal: AbortSignal = new AbortController().signal,
  callbacks: Parameters<typeof discoverSelection>[5] = {},
): Promise<DiscoveredItem[]> {
  const items: DiscoveredItem[] = []
  for await (const item of discoverSelection(descriptor, catalog, selection, rootPath, signal, callbacks)) {
    items.push(item)
  }
  return items
}

function makeMockPage(
  shareInstance: Uint8Array<ArrayBuffer>,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageIndex: number,
  pageCount: number,
  entries: readonly CatalogEntry[],
): CatalogPage {
  return Object.freeze({
    shareInstance,
    directoryId,
    directoryIdText: encodeBase64Url(directoryId),
    generation,
    generationText: encodeBase64Url(generation),
    pageIndex,
    pageCount,
    terminal: pageIndex === pageCount - 1,
    previousCommitment: new Uint8Array(32),
    entries: Object.freeze([...entries]),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 64,
  })
}

function makeFileEntry(group: number, index: number, name: string, expectedSize = 10_240n): Extract<CatalogEntry, { kind: 'file' }> {
  const id = makeNodeId(group, index)
  return Object.freeze({ kind: 'file', id, idText: encodeBase64Url(id), name, expectedSize })
}

function makeDirEntry(group: number, index: number, name: string): Extract<CatalogEntry, { kind: 'directory' }> {
  const id = makeNodeId(group, index)
  return Object.freeze({ kind: 'directory', id, idText: encodeBase64Url(id), name })
}

function makeStaleHintPolicy(
  rules: readonly {
    readonly kind: 'directory' | 'file'
    readonly entry: CatalogEntry
    readonly ancestry: readonly string[]
  }[],
): FrozenSelectionPolicy {
  const base = frozenSelectionPolicy(
    false,
    rules.map(rule => ({ kind: rule.kind, id: rule.entry.id.slice(), selected: true })),
  )
  return Object.freeze<FrozenSelectionPolicy>({
    defaultSelected: base.defaultSelected,
    canonicalRules: base.canonicalRules,
    draftRules: Object.freeze(rules.map(rule => Object.freeze({
      kind: rule.kind,
      id: rule.entry.id.slice(),
      selected: true,
      ancestry: Object.freeze([...rule.ancestry]),
    }))),
    selected: (entry, ancestry) => base.selected(entry, ancestry),
    directorySelected: (dirId, ancestry) => base.directorySelected(dirId, ancestry),
    decision: (entry, ancestry) => base.decision(entry, ancestry),
    shouldDiscover: (dirId, ancestry) => base.shouldDiscover(dirId, ancestry),
  })
}

describe('on-demand unselected discovery with real CatalogClient', () => {
  it('discovers a single file on page 0 of a wide directory in 0 extra RTT without committing the directory', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const widePages = Array.from({ length: 20 }, (_, pageIndex): SignedCatalogEntryInput[] => [{
      kind: 'file',
      id: makeNodeId(10, pageIndex),
      name: `file-${String(pageIndex).padStart(2, '0')}.bin`,
      expectedSize: 10_240n,
    }])
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x31), widePages)
    const fetchedWirePages: string[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), fetchedWirePages),
      store,
    })

    try {
      const browse = client.createBrowseSession()
      const page0 = await browse.browsePage(rootId, 0)
      browse.cancel()
      const target = page0.entries[0]!
      fetchedWirePages.length = 0

      const policy = new SelectionPolicy(false)
      policy.set(target, [rootIdText], true)
      const discovered = await collectDiscovery(fixture.descriptor, client, policy.snapshot())

      expect(discovered).toHaveLength(1)
      expect(discovered[0]).toMatchObject({ kind: 'file', relativePath: ['file-00.bin'] })
      expect(fetchedWirePages).toEqual([])
      expect(store.loadDirectory(rootIdText)).toBeUndefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('discovers a single file on a late cached page after early pages were LRU-evicted in 0 RTT', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const widePages = Array.from({ length: 12 }, (_, pageIndex): SignedCatalogEntryInput[] => [{
      kind: 'file',
      id: makeNodeId(11, pageIndex),
      name: `photo-${String(pageIndex).padStart(2, '0')}.jpg`,
      expectedSize: 4_096n,
    }])
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x32), widePages)
    const fetchedWirePages: string[] = []
    const store = new MemoryCatalogPageStore()
    // Tight browse cache keeps only ~3 pages so advancing to page 11 evicts pages 0..8.
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), fetchedWirePages),
      store,
      browseCacheLimits: { maxBytes: 5_000 },
    })

    try {
      const browse = client.createBrowseSession()
      const page11 = await browse.browsePage(rootId, 11)
      expect(browse.peekCachedPage(rootId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(rootId, 11)).toBeDefined()
      browse.cancel()
      fetchedWirePages.length = 0

      const target = page11.entries[0]!
      const policy = new SelectionPolicy(false)
      policy.set(target, [rootIdText], true)
      const discovered = await collectDiscovery(fixture.descriptor, client, policy.snapshot())

      expect(discovered).toHaveLength(1)
      expect(discovered[0]).toMatchObject({ kind: 'file', relativePath: ['photo-11.jpg'] })
      expect(fetchedWirePages).toEqual([])
      expect(store.loadDirectory(rootIdText)).toBeUndefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('traverses a wide unselected parent in 0 RTT for both subfolder and nested single-file downloads while still committing the selected subfolder', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const photosId = makeNodeId(20, 1)
    const photosIdText = encodeBase64Url(photosId)
    const tripId = makeNodeId(20, 2)
    const tripIdText = encodeBase64Url(tripId)
    const tripFileId = makeNodeId(20, 3)

    const rootSealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x41), [
      [{ kind: 'directory', id: photosId, name: 'Photos' }],
    ])
    const photosPages: SignedCatalogEntryInput[][] = Array.from({ length: 16 }, (_, pageIndex) => [{
      kind: 'file',
      id: makeNodeId(21, pageIndex),
      name: `img-${String(pageIndex).padStart(2, '0')}.jpg`,
      expectedSize: 1_024n,
    }])
    photosPages[0] = [
      { kind: 'directory', id: tripId, name: 'Trip' },
      ...photosPages[0]!,
    ]
    const photosSealed = await sealPages(fixture, photosId, signedCatalogIdentity(0x42), photosPages)
    const tripSealed = await sealPages(fixture, tripId, signedCatalogIdentity(0x43), [
      [{ kind: 'file', id: tripFileId, name: 'cover.jpg', expectedSize: 2_048n }],
    ])

    const fetchedWirePages: string[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(
        new Map([
          [rootIdText, rootSealed],
          [photosIdText, photosSealed],
          [tripIdText, tripSealed],
        ]),
        fetchedWirePages,
      ),
      store,
    })

    try {
      const browse = client.createBrowseSession()
      await browse.browsePage(rootId, 0)
      const photosPage0 = await browse.browsePage(photosId, 0)
      const tripPage0 = await browse.browsePage(tripId, 0)
      browse.cancel()
      fetchedWirePages.length = 0

      const tripEntry = photosPage0.entries.find(entry => entry.idText === tripIdText)!
      const coverEntry = tripPage0.entries[0]!

      // 1. Nested single-file download inside Trip: 0 wire RPCs, neither Photos nor Trip committed.
      const filePolicy = new SelectionPolicy(false)
      filePolicy.set(coverEntry, [rootIdText, photosIdText, tripIdText], true)
      const fileItems = await collectDiscovery(
        fixture.descriptor,
        client,
        filePolicy.snapshot(),
        ['Photos', 'Trip'],
      )
      expect(fileItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual(['file:cover.jpg'])
      expect(fetchedWirePages).toEqual([])
      expect(store.loadDirectory(photosIdText)).toBeUndefined()
      expect(store.loadDirectory(tripIdText)).toBeUndefined()

      // 2. Download subfolder Trip: 0 wire RPCs through Photos, Photos stays uncommitted, selected Trip commits.
      const folderPolicy = new SelectionPolicy(false)
      folderPolicy.set(tripEntry, [rootIdText, photosIdText], true)
      const folderItems = await collectDiscovery(
        fixture.descriptor,
        client,
        folderPolicy.snapshot(),
        ['Photos', 'Trip'],
      )
      expect(folderItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual([
        'directory:',
        'file:cover.jpg',
      ])
      expect(fetchedWirePages).toEqual([])
      expect(store.loadDirectory(photosIdText)).toBeUndefined()
      expect(store.loadDirectory(tripIdText)).toBeDefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('allows single-file download from a wide directory that exceeds MemoryCatalogPageStore budget', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const widePages = Array.from({ length: 10 }, (_, pageIndex): SignedCatalogEntryInput[] => [{
      kind: 'file',
      id: makeNodeId(30, pageIndex),
      name: `huge-${String(pageIndex).padStart(2, '0')}.dat`,
      expectedSize: 10_240n,
    }])
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x51), widePages)
    const fetchedWirePages: string[] = []
    // Cap committed transfer store below the 10-entry root so full loadDirectory fails with resource-limit.
    const store = new MemoryCatalogPageStore({ maxEntries: 5, maxMetadataBytes: 1024 * 1024 })
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), fetchedWirePages),
      store,
    })

    try {
      const browse = client.createBrowseSession()
      const page0 = await browse.browsePage(rootId, 0)
      browse.cancel()
      await expect(client.loadDirectory(rootId)).rejects.toSatisfy(
        error => error instanceof CatalogPageStoreError && error.kind === 'resource-limit',
      )
      fetchedWirePages.length = 0

      const target = page0.entries[0]!
      const policy = new SelectionPolicy(false)
      policy.set(target, [rootIdText], true)
      const discovered = await collectDiscovery(fixture.descriptor, client, policy.snapshot())

      expect(discovered).toHaveLength(1)
      expect(discovered[0]).toMatchObject({ kind: 'file', relativePath: ['huge-00.dat'] })
      expect(fetchedWirePages).toEqual([])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('still commits selected directories via loadDirectory so full-directory transfers retain store guarantees', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x52), [
      [{ kind: 'file', id: makeNodeId(31, 0), name: 'a.txt', expectedSize: 10n }],
      [{ kind: 'file', id: makeNodeId(31, 1), name: 'b.txt', expectedSize: 20n }],
    ])
    const fetchedWirePages: string[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), fetchedWirePages),
      store,
    })

    try {
      const discovered = await collectDiscovery(
        fixture.descriptor,
        client,
        new SelectionPolicy(true).snapshot(),
      )
      expect(discovered.map(item => item.relativePath.join('/'))).toEqual(['a.txt', 'b.txt'])
      expect(store.loadDirectory(rootIdText)).toBeDefined()
    } finally {
      client.close()
      fixture.close()
    }
  })
})

describe('deferred fallback resume', () => {
  it('resumes deferred parent pages on stale hints without re-emitting earlier matches or reading tail pages', async () => {
    const shareInstance = makeNodeId(40, 1)
    const rootId = makeNodeId(40, 2)
    const rootIdText = encodeBase64Url(rootId)
    const staleDir = makeDirEntry(40, 10, 'StaleDir')
    const actualDir = makeDirEntry(40, 11, 'ActualDir')
    const keptOnPage0 = makeFileEntry(40, 20, 'kept-page0.txt', 100n)
    const movedInActual = makeFileEntry(40, 21, 'moved.txt', 200n)

    const rootPages = [
      makeMockPage(shareInstance, rootId, makeNodeId(41, 1), 0, 4, [staleDir, keptOnPage0]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 1), 1, 4, [makeFileEntry(40, 30, 'filler-1.txt')]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 1), 2, 4, [actualDir]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 1), 3, 4, [makeFileEntry(40, 31, 'tail-unused.txt')]),
    ]
    const subPages = new Map<string, readonly CatalogPage[]>([
      [rootIdText, rootPages],
      [staleDir.idText, [makeMockPage(shareInstance, staleDir.id, makeNodeId(41, 2), 0, 1, [])]],
      [actualDir.idText, [makeMockPage(shareInstance, actualDir.id, makeNodeId(41, 3), 0, 1, [movedInActual])]],
    ])
    const deliveredPages: string[] = []
    const catalog: DiscoveryCatalog = {
      loadDirectory: async () => { throw new Error('loadDirectory should not be called for unselected dirs') },
      page: async () => { throw new Error('page should not be called for unselected dirs') },
      scanDirectoryUnordered: async (dirId: Uint8Array, onPage: CatalogScanPageVisitor) => {
        const idText = encodeBase64Url(dirId)
        for (const page of subPages.get(idText) ?? []) {
          deliveredPages.push(`${idText}#${page.pageIndex}`)
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(),
    }
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    // File 1 matches on root page 0; File 2 carries a stale hint into StaleDir while living in ActualDir (root page 2).
    const policy = makeStaleHintPolicy([
      { kind: 'file', entry: keptOnPage0, ancestry: [rootIdText] },
      { kind: 'file', entry: movedInActual, ancestry: [rootIdText, staleDir.idText] },
    ])
    const discoveredCallbacks: string[] = []
    const items = await collectDiscovery(descriptor, catalog, policy, [], new AbortController().signal, {
      onFileDiscovered: file => discoveredCallbacks.push(file.sourcePath.join('/')),
    })

    expect(items.map(item => `${item.kind}:${item.sourcePath.join('/')}`)).toEqual([
      'file:kept-page0.txt',
      'file:ActualDir/moved.txt',
    ])
    expect(discoveredCallbacks).toEqual(['kept-page0.txt', 'ActualDir/moved.txt'])
    // StaleDir ran before resuming root's deferred pages, and kept-page0.txt was emitted exactly once.
    expect(deliveredPages.indexOf(`${staleDir.idText}#0`)).toBeLessThan(
      deliveredPages.indexOf(`${rootIdText}#1`),
    )
    expect(deliveredPages).toContain(`${actualDir.idText}#0`)

    // When a stale-hint target moved to a later page of the parent itself, resuming stops on that page without reading tail pages.
    const movedOnRootPage2 = makeFileEntry(40, 22, 'moved-on-root.txt', 300n)
    const directRootPages = [
      makeMockPage(shareInstance, rootId, makeNodeId(41, 4), 0, 4, [staleDir]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 4), 1, 4, [makeFileEntry(40, 32, 'filler.txt')]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 4), 2, 4, [movedOnRootPage2]),
      makeMockPage(shareInstance, rootId, makeNodeId(41, 4), 3, 4, [makeFileEntry(40, 33, 'never-read.txt')]),
    ]
    const directDelivered: string[] = []
    const directCatalog: DiscoveryCatalog = {
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (dirId: Uint8Array, onPage: CatalogScanPageVisitor) => {
        const idText = encodeBase64Url(dirId)
        const pages = idText === rootIdText ? directRootPages : (subPages.get(idText) ?? [])
        for (const page of pages) {
          directDelivered.push(`${idText}#${page.pageIndex}`)
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(),
    }
    const directStalePolicy = makeStaleHintPolicy([
      { kind: 'file', entry: movedOnRootPage2, ancestry: [rootIdText, staleDir.idText] },
    ])
    const directItems = await collectDiscovery(descriptor, directCatalog, directStalePolicy)
    expect(directItems.map(item => item.sourcePath.join('/'))).toEqual(['moved-on-root.txt'])
    expect(directDelivered).not.toContain(`${rootIdText}#3`)
  })
})

describe('unselected ownership guards and mid-scan errors', () => {
  it('rejects duplicate explicit file IDs and colliding selected sibling names in unselected directories while ignoring collisions on unselected pages', async () => {
    const shareInstance = makeNodeId(50, 1)
    const rootId = makeNodeId(50, 2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    // 1. Duplicate fileId across page 0 and page 1 of an unselected directory -> failProtocol + CatalogClientError.
    const dupFile = makeFileEntry(50, 10, 'dup-a.txt')
    const dupFileClone: Extract<CatalogEntry, { kind: 'file' }> = Object.freeze({
      ...dupFile,
      name: 'dup-b.txt',
    })
    const secondTarget = makeFileEntry(50, 11, 'other.txt')
    const dupPages = [
      makeMockPage(shareInstance, rootId, makeNodeId(51, 1), 0, 2, [dupFile]),
      makeMockPage(shareInstance, rootId, makeNodeId(51, 1), 1, 2, [dupFileClone, secondTarget]),
    ]
    const dupProtocolReasons: CatalogProtocolError[] = []
    const dupCatalog: DiscoveryCatalog = {
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        for (const page of dupPages) {
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(dupProtocolReasons),
    }
    const dupPolicy = frozenSelectionPolicy(false, [
      { kind: 'file', id: dupFile.id.slice(), selected: true },
      { kind: 'file', id: secondTarget.id.slice(), selected: true },
    ])
    const dupNotified: string[] = []
    const dupFailedDirs: string[] = []
    await expect(
      collectDiscovery(descriptor, dupCatalog, dupPolicy, [], new AbortController().signal, {
        onDirectoryFailed: id => dupFailedDirs.push(id),
        onFileDiscovered: file => dupNotified.push(file.entry.idText),
      }),
    ).rejects.toSatisfy(
      error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
    )
    expect(dupProtocolReasons).toHaveLength(1)
    expect(dupFailedDirs).toEqual([rootIdText])
    // Corrupted scan throws before yielding or notifying onFileDiscovered.
    expect(dupNotified).toEqual([])

    // 2. Cross-page portable sibling name collision among two explicitly selected files -> failProtocol + CatalogClientError.
    const upper = makeFileEntry(50, 20, 'Apple.txt')
    const lower = makeFileEntry(50, 21, 'apple.txt')
    const collisionPages = [
      makeMockPage(shareInstance, rootId, makeNodeId(51, 2), 0, 2, [upper]),
      makeMockPage(shareInstance, rootId, makeNodeId(51, 2), 1, 2, [lower]),
    ]
    const visitedCollisionPages: number[] = []
    const collisionProtocolReasons: CatalogProtocolError[] = []
    const collisionCatalog: DiscoveryCatalog = {
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        for (const page of collisionPages) {
          visitedCollisionPages.push(page.pageIndex)
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(collisionProtocolReasons),
    }
    const bothSelected = frozenSelectionPolicy(false, [
      { kind: 'file', id: upper.id.slice(), selected: true },
      { kind: 'file', id: lower.id.slice(), selected: true },
    ])
    await expect(collectDiscovery(descriptor, collisionCatalog, bothSelected)).rejects.toSatisfy(
      error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
    )
    expect(collisionProtocolReasons).toHaveLength(1)

    // 3. When only Apple.txt (page 0) is selected, unselected apple.txt on page 1 is never read.
    visitedCollisionPages.length = 0
    const onlyUpper = frozenSelectionPolicy(false, [{ kind: 'file', id: upper.id.slice(), selected: true }])
    const singleResult = await collectDiscovery(descriptor, collisionCatalog, onlyUpper)
    expect(singleResult.map(item => item.relativePath.join('/'))).toEqual(['Apple.txt'])
    expect(visitedCollisionPages).toEqual([0])
    expect(collisionProtocolReasons).toHaveLength(1)

    // 4. Non-protocol visitor TypeError (e.g. path exceeding portable path budget) propagates directly
    //    without triggering failProtocol or being swallowed into per-directory failure handling.
    const pathLimitProtocolReasons: CatalogProtocolError[] = []
    const pathLimitFailedDirs: string[] = []
    const oversizedEntry = makeFileEntry(50, 22, 'b'.repeat(4097))
    const oversizedCatalog: DiscoveryCatalog = {
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        onPage(makeMockPage(shareInstance, rootId, makeNodeId(51, 4), 0, 1, [oversizedEntry]))
      },
      failProtocol: makeMockFailProtocol(pathLimitProtocolReasons),
    }
    const oversizedPolicy = frozenSelectionPolicy(false, [
      { kind: 'file', id: oversizedEntry.id.slice(), selected: true },
    ])
    await expect(
      collectDiscovery(descriptor, oversizedCatalog, oversizedPolicy, [], new AbortController().signal, {
        onDirectoryFailed: id => pathLimitFailedDirs.push(id),
      }),
    ).rejects.toBeInstanceOf(TypeError)
    expect(pathLimitProtocolReasons).toEqual([])
    expect(pathLimitFailedDirs).toEqual([])
  })

  it('rejects duplicate directory or explicit file identities spanning unselected and selected branches', async () => {
    const shareInstance = makeNodeId(60, 1)
    const rootId = makeNodeId(60, 2)
    const rootIdText = encodeBase64Url(rootId)
    const unselectedDir = makeDirEntry(60, 10, 'Unselected')
    const selectedDir = makeDirEntry(60, 11, 'Selected')
    const aliasedSubdir = makeDirEntry(60, 12, 'SharedSub')
    const keepFile = makeFileEntry(60, 13, 'keep.txt')

    const pagesByDir = new Map<string, readonly CatalogPage[]>([
      [rootIdText, [makeMockPage(shareInstance, rootId, makeNodeId(61, 1), 0, 1, [unselectedDir, selectedDir])]],
      [unselectedDir.idText, [makeMockPage(shareInstance, unselectedDir.id, makeNodeId(61, 2), 0, 1, [aliasedSubdir, keepFile])]],
      [selectedDir.idText, [makeMockPage(shareInstance, selectedDir.id, makeNodeId(61, 3), 0, 1, [aliasedSubdir])]],
      [aliasedSubdir.idText, [makeMockPage(shareInstance, aliasedSubdir.id, makeNodeId(61, 4), 0, 1, [])]],
    ])
    const committedFor = (id: Uint8Array<ArrayBuffer>): CommittedDirectory => {
      const idText = encodeBase64Url(id)
      const pages = pagesByDir.get(idText)!
      return Object.freeze({
        directoryId: id,
        directoryIdText: idText,
        generation: pages[0]!.generation,
        generationText: pages[0]!.generationText,
        pageCount: pages.length,
        entryCount: pages.reduce((sum, page) => sum + page.entries.length, 0),
        omittedCount: 0n,
        terminalCommitment: new Uint8Array(32),
      })
    }
    const dirAliasProtocolReasons: CatalogProtocolError[] = []
    const catalog: DiscoveryCatalog = {
      loadDirectory: async (dirId) => committedFor(dirId as Uint8Array<ArrayBuffer>),
      page: async (committed, pageIndex) => pagesByDir.get(committed.directoryIdText)![pageIndex]!,
      scanDirectoryUnordered: async (dirId, onPage) => {
        for (const page of pagesByDir.get(encodeBase64Url(dirId)) ?? []) {
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(dirAliasProtocolReasons),
    }
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    // 1. Unselected branch visits aliasedSubdir first; selected branch must failProtocol instead of silently skipping it.
    const dirAliasPolicy = new SelectionPolicy(false)
    dirAliasPolicy.set(selectedDir, [rootIdText], true)
    dirAliasPolicy.set(keepFile, [rootIdText, unselectedDir.idText], true)
    await expect(collectDiscovery(descriptor, catalog, dirAliasPolicy.snapshot())).rejects.toSatisfy(
      error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
    )
    expect(dirAliasProtocolReasons).toHaveLength(1)

    // 2. Explicit file target duplicated inside a selected sibling directory also fails protocol regardless of visit order.
    const dupFilePages = new Map<string, readonly CatalogPage[]>([
      [rootIdText, [makeMockPage(shareInstance, rootId, makeNodeId(61, 5), 0, 1, [selectedDir, unselectedDir])]],
      [selectedDir.idText, [makeMockPage(shareInstance, selectedDir.id, makeNodeId(61, 6), 0, 1, [keepFile])]],
      [unselectedDir.idText, [makeMockPage(shareInstance, unselectedDir.id, makeNodeId(61, 7), 0, 1, [keepFile])]],
    ])
    const fileAliasProtocolReasons: CatalogProtocolError[] = []
    const dupFileCatalog: DiscoveryCatalog = {
      loadDirectory: async (dirId) => {
        const id = dirId as Uint8Array<ArrayBuffer>
        const idText = encodeBase64Url(id)
        const pages = dupFilePages.get(idText)!
        return Object.freeze({
          directoryId: id,
          directoryIdText: idText,
          generation: pages[0]!.generation,
          generationText: pages[0]!.generationText,
          pageCount: pages.length,
          entryCount: pages.reduce((sum, page) => sum + page.entries.length, 0),
          omittedCount: 0n,
          terminalCommitment: new Uint8Array(32),
        })
      },
      page: async (committed, pageIndex) => dupFilePages.get(committed.directoryIdText)![pageIndex]!,
      scanDirectoryUnordered: async (dirId, onPage) => {
        for (const page of dupFilePages.get(encodeBase64Url(dirId)) ?? []) {
          if (onPage(page) === 'stop') return
        }
      },
      failProtocol: makeMockFailProtocol(fileAliasProtocolReasons),
    }
    const fileAliasPolicy = new SelectionPolicy(false)
    fileAliasPolicy.set(selectedDir, [rootIdText], true)
    fileAliasPolicy.set(keepFile, [rootIdText, unselectedDir.idText], true)
    await expect(collectDiscovery(descriptor, dupFileCatalog, fileAliasPolicy.snapshot())).rejects.toSatisfy(
      error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
    )
    expect(fileAliasProtocolReasons).toHaveLength(1)
  })

  it('handles mid-scan directory failures cleanly for partial vs all-or-nothing outputs and fails fast on CatalogClientError', async () => {
    const shareInstance = makeNodeId(70, 1)
    const rootId = makeNodeId(70, 2)
    const rootIdText = encodeBase64Url(rootId)
    const fileA = makeFileEntry(70, 10, 'page0.txt', 50n)
    const missingB = makeFileEntry(70, 11, 'page1.txt', 60n)
    const page0 = makeMockPage(shareInstance, rootId, makeNodeId(71, 1), 0, 2, [fileA])
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor
    const policy = frozenSelectionPolicy(false, [
      { kind: 'file', id: fileA.id.slice(), selected: true },
      { kind: 'file', id: missingB.id.slice(), selected: true },
    ])

    const makeFailingCatalog = (errorToThrow: Error): DiscoveryCatalog => ({
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        if (onPage(page0) === 'stop') return
        throw errorToThrow
      },
      failProtocol: makeMockFailProtocol(),
    })

    // 1. Resumable/partial output: yields page-0 match, records directory failure, suppresses false unmatched target.
    let unmatched: readonly MissingSelectionTarget[] | undefined
    const partialFailedDirs: string[] = []
    const partialDiscovered: string[] = []
    const partialItems = await collectDiscovery(
      descriptor,
      makeFailingCatalog(new Error('transient page-1 failure')),
      policy,
      [],
      new AbortController().signal,
      {
        onDirectoryFailed: id => partialFailedDirs.push(id),
        onFileDiscovered: file => partialDiscovered.push(file.entry.idText),
        onUnmatchedTargets: targets => { unmatched = targets },
      },
    )
    expect(partialItems.map(item => item.relativePath.join('/'))).toEqual(['page0.txt'])
    expect(partialDiscovered).toEqual([fileA.idText])
    expect(partialFailedDirs).toEqual([rootIdText])
    expect(unmatched).toBeUndefined()

    // 2. All-or-nothing output aborting in onDirectoryFailed: stops via AbortError without yielding or firing onFileDiscovered.
    const abortController = new AbortController()
    const abortedDiscovered: string[] = []
    await expect(
      collectDiscovery(
        descriptor,
        makeFailingCatalog(new Error('transient page-1 failure')),
        policy,
        [],
        abortController.signal,
        {
          onDirectoryFailed: () => abortController.abort(new DOMException('All-or-nothing aborted', 'AbortError')),
          onFileDiscovered: file => abortedDiscovered.push(file.entry.idText),
        },
      ),
    ).rejects.toMatchObject({ name: 'AbortError' })
    expect(abortedDiscovered).toEqual([])

    // 3. Share-wide CatalogClientError fails fast without yielding partial matches.
    const protocolDiscovered: string[] = []
    await expect(
      collectDiscovery(
        descriptor,
        makeFailingCatalog(new CatalogClientError('Catalog protocol violation')),
        policy,
        [],
        new AbortController().signal,
        {
          onFileDiscovered: file => protocolDiscovered.push(file.entry.idText),
        },
      ),
    ).rejects.toBeInstanceOf(CatalogClientError)
    expect(protocolDiscovered).toEqual([])
  })
})

describe('failProtocol closure and browse-cache invalidation with real CatalogClient', () => {
  it('calls failProtocol and clears browse cache on cross-page duplicate node ID in an unselected directory', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const dupFileId = makeNodeId(80, 1)
    const otherFileId = makeNodeId(80, 2)
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x81), [
      [{ kind: 'file', id: dupFileId, name: 'a-first.bin', expectedSize: 128n }],
      [
        { kind: 'file', id: dupFileId, name: 'b-second.bin', expectedSize: 128n },
        { kind: 'file', id: otherFileId, name: 'c-other.bin', expectedSize: 256n },
      ],
    ])
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), [], protocolFailures),
      store: new MemoryCatalogPageStore(),
    })

    try {
      const browse = client.createBrowseSession()
      await browse.browsePage(rootId, 0)
      await browse.browsePage(rootId, 1)
      expect(browse.peekCachedPage(rootId, 0)).toBeDefined()
      expect(browse.peekCachedPage(rootId, 1)).toBeDefined()

      const policy = frozenSelectionPolicy(false, [
        { kind: 'file', id: dupFileId.slice(), selected: true },
        { kind: 'file', id: otherFileId.slice(), selected: true },
      ])
      const failedDirs: string[] = []
      const discovered: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, client, policy, [], new AbortController().signal, {
          onDirectoryFailed: id => failedDirs.push(id),
          onFileDiscovered: file => discovered.push(file.entry.idText),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )

      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(failedDirs).toEqual([rootIdText])
      expect(discovered).toEqual([])
      expect(browse.peekCachedPage(rootId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(rootId, 1)).toBeUndefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('calls failProtocol and clears browse cache on cross-page portable sibling name collision in an unselected directory', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const upperId = makeNodeId(81, 1)
    const lowerId = makeNodeId(81, 2)
    const sealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x82), [
      [{ kind: 'file', id: upperId, name: 'Apple.txt', expectedSize: 64n }],
      [{ kind: 'file', id: lowerId, name: 'apple.txt', expectedSize: 64n }],
    ])
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), [], protocolFailures),
      store: new MemoryCatalogPageStore(),
    })

    try {
      const browse = client.createBrowseSession()
      await browse.browsePage(rootId, 0)
      await browse.browsePage(rootId, 1)
      expect(browse.peekCachedPage(rootId, 0)).toBeDefined()

      const policy = frozenSelectionPolicy(false, [
        { kind: 'file', id: upperId.slice(), selected: true },
        { kind: 'file', id: lowerId.slice(), selected: true },
      ])
      await expect(collectDiscovery(fixture.descriptor, client, policy)).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )

      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(browse.peekCachedPage(rootId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(rootId, 1)).toBeUndefined()
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('calls failProtocol and clears all poisoned browse cache on cross-boundary conflicts and committed unselected scans', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const unselectedId = makeNodeId(82, 1)
    const unselectedIdText = encodeBase64Url(unselectedId)
    const selectedId = makeNodeId(82, 2)
    const selectedIdText = encodeBase64Url(selectedId)
    const aliasedSubId = makeNodeId(82, 3)
    const keepFileId = makeNodeId(82, 4)

    const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x83), [
          [
            { kind: 'directory', id: selectedId, name: 'Selected' },
            { kind: 'directory', id: unselectedId, name: 'Unselected' },
          ],
        ]),
      ],
      [
        unselectedIdText,
        await sealPages(fixture, unselectedId, signedCatalogIdentity(0x84), [
          [
            { kind: 'directory', id: aliasedSubId, name: 'SharedSub' },
            { kind: 'file', id: keepFileId, name: 'keep.txt', expectedSize: 512n },
          ],
        ]),
      ],
      [
        selectedIdText,
        await sealPages(fixture, selectedId, signedCatalogIdentity(0x85), [
          [{ kind: 'directory', id: aliasedSubId, name: 'SharedSub' }],
        ]),
      ],
    ])
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, [], protocolFailures),
      store: new MemoryCatalogPageStore(),
    })

    try {
      const browse = client.createBrowseSession()
      const rootPage = await browse.browsePage(rootId, 0)
      const unselectedPage = await browse.browsePage(unselectedId, 0)
      browse.cancel()
      expect(browse.peekCachedPage(rootId, 0)).toBeDefined()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeDefined()

      const selectedEntry = rootPage.entries.find(entry => entry.idText === selectedIdText)!
      const keepEntry = unselectedPage.entries.find(entry => entry.idText === encodeBase64Url(keepFileId))!

      // 1. Unselected branch runs guided first and caches SharedSub; selected branch commits via
      //    loadDirectory and detects the cross-boundary alias inside discoverSelectedDirectory.
      const policy = new SelectionPolicy(false)
      policy.set(selectedEntry, [rootIdText], true)
      policy.set(keepEntry, [rootIdText, unselectedIdText], true)
      const failedDirs: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, client, policy.snapshot(), [], new AbortController().signal, {
          onDirectoryFailed: id => failedDirs.push(id),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )

      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(failedDirs).toEqual([selectedIdText])
      // Share-wide browse invalidation clears poisoned uncommitted pages from root and Unselected.
      expect(browse.peekCachedPage(rootId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeUndefined()

      // 2. When a previously committed directory (selectedId from step 1) is later scanned as an
      //    unselected directory via scanCommitted and triggers a cross-directory alias, it still
      //    invokes failProtocol and clears uncommitted browse caches.
      await browse.browsePage(unselectedId, 0)
      browse.cancel()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeDefined()
      const committedScanPolicy = new SelectionPolicy(false)
      committedScanPolicy.set(keepEntry, [rootIdText, unselectedIdText], true)
      const missingTarget = makeFileEntry(82, 99, 'missing.bin')
      committedScanPolicy.set(missingTarget, [rootIdText, selectedIdText], true)
      const committedFailedDirs: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, client, committedScanPolicy.snapshot(), [], new AbortController().signal, {
          onDirectoryFailed: id => committedFailedDirs.push(id),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(protocolFailures).toHaveLength(2)
      expect(committedFailedDirs).toEqual([selectedIdText])
      expect(browse.peekCachedPage(unselectedId, 0)).toBeUndefined()

      // 3. failProtocol rejects with a closed-client error without invoking operations after close.
      client.close()
      await expect(
        client.failProtocol(new CatalogProtocolError('Closed client check')),
      ).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(2)
    } finally {
      client.close()
      fixture.close()
    }
  })
})
