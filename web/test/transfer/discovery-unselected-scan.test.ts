import { describe, expect, it } from 'vitest'

import {
  CatalogClient,
  CatalogClientError,
  CatalogProtocolError,
  type CatalogOperationClient,
} from '../../src/catalog/client'
import {
  CatalogPageStoreError,
  MemoryCatalogPageStore,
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
import { mockDiscoveryCatalog } from './share-fixture'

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
    const catalog = mockDiscoveryCatalog({
      loadDirectory: async () => { throw new Error('loadDirectory should not be called for unselected dirs') },
      page: async () => { throw new Error('page should not be called for unselected dirs') },
      scanDirectoryUnordered: async (dirId, onPage) => {
        const idText = encodeBase64Url(dirId)
        for (const page of subPages.get(idText) ?? []) {
          deliveredPages.push(`${idText}#${page.pageIndex}`)
          if (onPage(page) === 'stop') return
        }
      },
    })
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
    const directCatalog = mockDiscoveryCatalog({
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (dirId, onPage) => {
        const idText = encodeBase64Url(dirId)
        const pages = idText === rootIdText ? directRootPages : (subPages.get(idText) ?? [])
        for (const page of pages) {
          directDelivered.push(`${idText}#${page.pageIndex}`)
          if (onPage(page) === 'stop') return
        }
      },
    })
    const directStalePolicy = makeStaleHintPolicy([
      { kind: 'file', entry: movedOnRootPage2, ancestry: [rootIdText, staleDir.idText] },
    ])
    const directItems = await collectDiscovery(descriptor, directCatalog, directStalePolicy)
    expect(directItems.map(item => item.sourcePath.join('/'))).toEqual(['moved-on-root.txt'])
    expect(directDelivered).not.toContain(`${rootIdText}#3`)
  })
})

describe('unselected visitor errors and mid-scan failures', () => {
  it('propagates non-protocol visitor TypeErrors directly without invoking onDirectoryFailed', async () => {
    const shareInstance = makeNodeId(50, 1)
    const rootId = makeNodeId(50, 2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const pathLimitFailedDirs: string[] = []
    const oversizedEntry = makeFileEntry(50, 22, 'b'.repeat(4097))
    const oversizedCatalog = mockDiscoveryCatalog({
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        onPage(makeMockPage(shareInstance, rootId, makeNodeId(51, 4), 0, 1, [oversizedEntry]))
      },
    })
    const oversizedPolicy = frozenSelectionPolicy(false, [
      { kind: 'file', id: oversizedEntry.id.slice(), selected: true },
    ])
    await expect(
      collectDiscovery(descriptor, oversizedCatalog, oversizedPolicy, [], new AbortController().signal, {
        onDirectoryFailed: id => pathLimitFailedDirs.push(id),
      }),
    ).rejects.toBeInstanceOf(TypeError)
    expect(pathLimitFailedDirs).toEqual([])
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

    const makeFailingCatalog = (errorToThrow: Error): DiscoveryCatalog => mockDiscoveryCatalog({
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => {
        if (onPage(page0) === 'stop') return
        throw errorToThrow
      },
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

  it('skips claiming and materializing non-traversable subdirectories after matching the final target or when excluded', async () => {
    const shareInstance = makeNodeId(90, 1)
    const rootId = makeNodeId(90, 2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    // 1. Unselected directory: subdirectories before the final target stay eligible for fallback
    //    and are claimed, while trailing bystander subdirectories on the same page are skipped.
    const beforeDir = makeDirEntry(90, 10, 'a-before-dir')
    const targetFile = makeFileEntry(90, 11, 'b-target.txt', 128n)
    const trailingDir = makeDirEntry(90, 12, 'z'.repeat(4097))
    const unselectedPage = makeMockPage(shareInstance, rootId, makeNodeId(91, 1), 0, 1, [
      beforeDir,
      targetFile,
      trailingDir,
    ])
    const claimed: string[] = []
    const unselectedCatalog: DiscoveryCatalog = {
      createDiscoverySession: () => ({
        loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
        page: async () => { throw new Error('unexpected page') },
        scanDirectoryUnordered: async (_dirId, onPage) => {
          onPage(unselectedPage, {
            claimEntry: (entry) => {
              claimed.push(`${entry.kind}:${entry.idText}`)
            },
          })
        },
        findEntry: async () => { throw new Error('unexpected findEntry') },
        completeDirectoryScan: () => undefined,
      }),
    }
    const targetPolicy = frozenSelectionPolicy(false, [
      { kind: 'file', id: targetFile.id.slice(), selected: true },
    ])
    const unselectedItems = await collectDiscovery(descriptor, unselectedCatalog, targetPolicy)
    expect(unselectedItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual([
      'file:b-target.txt',
    ])
    expect(claimed).toEqual([
      `directory:${beforeDir.idText}`,
      `file:${targetFile.idText}`,
    ])

    // 2. Selected directory: explicitly excluded subdirectories with no remaining positive targets
    //    return before visitedDirectories registration or path materialization.
    const keepFile = makeFileEntry(90, 20, 'keep.txt', 64n)
    const excludedDir = makeDirEntry(90, 21, 'x'.repeat(4097))
    const selectedPage = makeMockPage(shareInstance, rootId, makeNodeId(91, 2), 0, 1, [
      keepFile,
      excludedDir,
    ])
    const committedRoot = Object.freeze({
      directoryId: rootId,
      directoryIdText: rootIdText,
      generation: selectedPage.generation,
      generationText: selectedPage.generationText,
      pageCount: 1,
      entryCount: 2,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    const selectedCatalog = mockDiscoveryCatalog({
      loadDirectory: async () => committedRoot,
      page: async () => selectedPage,
    })
    const excludePolicy = frozenSelectionPolicy(true, [
      { kind: 'directory', id: excludedDir.id.slice(), selected: false },
    ])
    const selectedItems = await collectDiscovery(descriptor, selectedCatalog, excludePolicy)
    expect(selectedItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual([
      'file:keep.txt',
    ])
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

      // 1. Cross-page duplicate when both occurrences are selected targets.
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

      // 2. Duplicate on page 1 is also caught via read-only claimed-node check even when only
      //    page 0's occurrence and another page-1 file are selected (page 1's duplicate is unselected).
      const unselectedDupId = makeNodeId(80, 3)
      const secondDupSealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x81), [
        [{ kind: 'file', id: dupFileId, name: 'a-first.bin', expectedSize: 128n }],
        [
          { kind: 'file', id: dupFileId, name: 'b-unselected-dup.bin', expectedSize: 128n },
          { kind: 'file', id: unselectedDupId, name: 'c-other.bin', expectedSize: 256n },
        ],
      ])
      const dup2Failures: unknown[] = []
      const client2 = new CatalogClient({
        descriptor: fixture.descriptor,
        operations: makeWireOperations(new Map([[rootIdText, secondDupSealed]]), [], dup2Failures),
        store: new MemoryCatalogPageStore(),
      })
      try {
        const policy2 = frozenSelectionPolicy(false, [
          { kind: 'file', id: dupFileId.slice(), selected: true },
          { kind: 'file', id: unselectedDupId.slice(), selected: true },
        ])
        await expect(collectDiscovery(fixture.descriptor, client2, policy2)).rejects.toSatisfy(
          error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
        )
        expect(dup2Failures).toHaveLength(1)
        expect(dup2Failures[0]).toBeInstanceOf(CatalogProtocolError)
      } finally {
        client2.close()
      }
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
    const fetchedWirePages: string[] = []
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, sealed]]), fetchedWirePages, protocolFailures),
      store: new MemoryCatalogPageStore(),
    })

    try {
      // 1. Selecting only Apple.txt on page 0 stops early without reading page 1.
      const onlyUpper = frozenSelectionPolicy(false, [{ kind: 'file', id: upperId.slice(), selected: true }])
      const single = await collectDiscovery(fixture.descriptor, client, onlyUpper)
      expect(single.map(item => item.relativePath.join('/'))).toEqual(['Apple.txt'])
      expect(fetchedWirePages).toEqual([`${rootIdText}#0`])
      expect(protocolFailures).toEqual([])

      // 2. Selecting both colliding siblings across pages triggers failProtocol and clears browse cache.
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

  it('calls failProtocol on cross-page portable sibling name collisions involving traversed unselected ancestor directories', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const upperDir = makeDirEntry(81, 10, 'Docs')
    const lowerDir = makeDirEntry(81, 11, 'docs')
    const fileInUpper = makeFileEntry(81, 12, 'a.txt', 32n)
    const fileInLower = makeFileEntry(81, 13, 'b.txt', 32n)
    const collidingFile = makeFileEntry(81, 14, 'docs', 48n)
    const upperSealed = await sealPages(fixture, upperDir.id, signedCatalogIdentity(0x87), [[fileInUpper]])

    const cases: readonly {
      readonly rootPages: readonly (readonly SignedCatalogEntryInput[])[]
      readonly generationByte: number
      readonly browsePages: readonly number[]
      readonly policy: FrozenSelectionPolicy
      readonly expectedFetches?: readonly string[]
    }[] = [
      {
        // 1. Two colliding unselected ancestor directories across deferred fallback resume.
        rootPages: [[upperDir], [lowerDir]],
        generationByte: 0x86,
        browsePages: [0],
        policy: makeStaleHintPolicy([
          { kind: 'file', entry: fileInUpper, ancestry: [rootIdText, upperDir.idText] },
          { kind: 'file', entry: fileInLower, ancestry: [rootIdText, upperDir.idText] },
        ]),
        expectedFetches: [`${upperDir.idText}#0`, `${rootIdText}#1`],
      },
      {
        // 2. Unselected ancestor directory (page 0) colliding with a selected sibling file (page 1).
        rootPages: [[upperDir], [collidingFile]],
        generationByte: 0x89,
        browsePages: [0, 1],
        policy: frozenSelectionPolicy(false, [
          { kind: 'file', id: fileInUpper.id.slice(), selected: true },
          { kind: 'file', id: collidingFile.id.slice(), selected: true },
        ]),
      },
    ]

    try {
      for (const testCase of cases) {
        const fetchedWirePages: string[] = []
        const protocolFailures: unknown[] = []
        const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
          [rootIdText, await sealPages(fixture, rootId, signedCatalogIdentity(testCase.generationByte), testCase.rootPages)],
          [upperDir.idText, upperSealed],
        ])
        const client = new CatalogClient({
          descriptor: fixture.descriptor,
          operations: makeWireOperations(sealedByDir, fetchedWirePages, protocolFailures),
          store: new MemoryCatalogPageStore(),
        })
        try {
          const browse = client.createBrowseSession()
          for (const pageIndex of testCase.browsePages) await browse.browsePage(rootId, pageIndex)
          browse.cancel()
          fetchedWirePages.length = 0

          await expect(collectDiscovery(fixture.descriptor, client, testCase.policy)).rejects.toSatisfy(
            error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
          )
          expect(protocolFailures).toHaveLength(1)
          expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
          for (const pageIndex of testCase.browsePages) {
            expect(browse.peekCachedPage(rootId, pageIndex)).toBeUndefined()
          }
          if (testCase.expectedFetches !== undefined) {
            expect(fetchedWirePages).toEqual(testCase.expectedFetches)
          }
        } finally {
          client.close()
        }
      }
    } finally {
      fixture.close()
    }
  })
})

describe('cross-boundary store ownership and bounded unselected scans with real CatalogClient', () => {
  it('catches cross-boundary inherited-file aliases against committed store in both visit orders without indexing unselected files', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const selectedId = makeNodeId(85, 1)
    const selectedIdText = encodeBase64Url(selectedId)
    const unselectedId = makeNodeId(85, 2)
    const unselectedIdText = encodeBase64Url(unselectedId)
    const inheritedFileId = makeNodeId(85, 3)
    const keepFileId = makeNodeId(85, 4)

    // Case 1: SelectedDir commits FIRST (with inherited file inheritedFileId), then UnselectedDir
    // scans a page containing an unselected entry with the same ID -> store.nodeOwner catches it in O(1).
    const selectedFirstPages = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x91), [
          [
            { kind: 'directory', id: selectedId, name: 'Selected' },
            { kind: 'directory', id: unselectedId, name: 'Unselected' },
          ],
        ]),
      ],
      [
        selectedIdText,
        await sealPages(fixture, selectedId, signedCatalogIdentity(0x92), [
          [{ kind: 'file', id: inheritedFileId, name: 'inherited.txt', expectedSize: 64n }],
        ]),
      ],
      [
        unselectedIdText,
        await sealPages(fixture, unselectedId, signedCatalogIdentity(0x93), [
          [
            { kind: 'file', id: inheritedFileId, name: 'alias-unselected.txt', expectedSize: 64n },
            { kind: 'file', id: keepFileId, name: 'keep.txt', expectedSize: 32n },
          ],
        ]),
      ],
    ])
    const case1Failures: unknown[] = []
    const client1 = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(selectedFirstPages, [], case1Failures),
      store: new MemoryCatalogPageStore(),
    })
    try {
      // Pre-commit SelectedDir so its inherited file is owned in MemoryCatalogPageStore.
      await client1.loadDirectory(selectedId)
      const browse = client1.createBrowseSession()
      await browse.browsePage(unselectedId, 0)
      browse.cancel()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeDefined()

      // Download keep.txt from UnselectedDir (SelectedDir is not even in this policy);
      // store.nodeOwner catches alias-unselected.txt immediately in O(1).
      const policy1 = frozenSelectionPolicy(false, [
        { kind: 'file', id: keepFileId.slice(), selected: true },
      ])
      const failedDirs1: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, client1, policy1, [], new AbortController().signal, {
          onDirectoryFailed: id => failedDirs1.push(id),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(case1Failures).toHaveLength(1)
      expect(case1Failures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(failedDirs1).toEqual([unselectedIdText])
      expect(browse.peekCachedPage(unselectedId, 0)).toBeUndefined()
    } finally {
      client1.close()
    }

    // Case 2: UnselectedDir runs guided FIRST (traversing ancestor directory alias inheritedFileId),
    // then SelectedDir commits via loadDirectory containing inherited file inheritedFileId ->
    // session.loadDirectory catches the cross-boundary alias before yielding any file from SelectedDir.
    const inheritedFileIdText = encodeBase64Url(inheritedFileId)
    const unselectedFirstPages = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x94), [
          [
            { kind: 'directory', id: selectedId, name: 'Selected' },
            { kind: 'directory', id: unselectedId, name: 'Unselected' },
          ],
        ]),
      ],
      [
        unselectedIdText,
        await sealPages(fixture, unselectedId, signedCatalogIdentity(0x95), [
          [{ kind: 'directory', id: inheritedFileId, name: 'AliasedAsDir' }],
        ]),
      ],
      [
        inheritedFileIdText,
        await sealPages(fixture, inheritedFileId, signedCatalogIdentity(0x98), [
          [{ kind: 'file', id: keepFileId, name: 'keep.txt', expectedSize: 32n }],
        ]),
      ],
      [
        selectedIdText,
        await sealPages(fixture, selectedId, signedCatalogIdentity(0x96), [
          [
            { kind: 'file', id: makeNodeId(85, 9), name: 'a-earlier.txt', expectedSize: 16n },
            { kind: 'file', id: makeNodeId(85, 10), name: 'b-extra.txt', expectedSize: 16n },
            { kind: 'file', id: makeNodeId(85, 11), name: 'c-extra.txt', expectedSize: 16n },
            { kind: 'file', id: inheritedFileId, name: 'z-inherited.txt', expectedSize: 64n },
          ],
        ]),
      ],
    ])
    const case2Failures: unknown[] = []
    const client2 = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(unselectedFirstPages, [], case2Failures),
      store: new MemoryCatalogPageStore(),
    })
    try {
      const browse = client2.createBrowseSession()
      const rootPage = await browse.browsePage(rootId, 0)
      await browse.browsePage(unselectedId, 0)
      const aliasedPage = await browse.browsePage(inheritedFileId, 0)
      browse.cancel()
      const selectedEntry = rootPage.entries.find(entry => entry.idText === selectedIdText)!
      const keepEntry = aliasedPage.entries.find(entry => entry.idText === encodeBase64Url(keepFileId))!

      const policy2 = new SelectionPolicy(false)
      policy2.set(selectedEntry, [rootIdText], true)
      policy2.set(keepEntry, [rootIdText, unselectedIdText, inheritedFileIdText], true)
      const discovered2: string[] = []
      const failedDirs2: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, client2, policy2.snapshot(), [], new AbortController().signal, {
          onDirectoryFailed: id => failedDirs2.push(id),
          onFileDiscovered: file => discovered2.push(file.sourcePath.join('/')),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(case2Failures).toHaveLength(1)
      expect(case2Failures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(failedDirs2).toEqual([selectedIdText])
      // SelectedDir failed before yielding a-earlier.txt; only keep.txt from Unselected/AliasedAsDir was emitted earlier.
      expect(discovered2).toEqual(['Unselected/AliasedAsDir/keep.txt'])
      expect(browse.peekCachedPage(unselectedId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(inheritedFileId, 0)).toBeUndefined()
    } finally {
      client2.close()
    }

    // Case 3: Bounded memory regression — scanning past unselected files exceeding tight store budget
    // to locate a single file on the final page succeeds without committing or indexing unselected files.
    const widePages = Array.from({ length: 12 }, (_, pageIndex): SignedCatalogEntryInput[] => [{
      kind: 'file',
      id: makeNodeId(86, pageIndex),
      name: `file-${String(pageIndex).padStart(2, '0')}.bin`,
      expectedSize: 1_024n,
    }])
    const wideSealed = await sealPages(fixture, rootId, signedCatalogIdentity(0x97), widePages)
    const tightStore = new MemoryCatalogPageStore({ maxEntries: 4, maxMetadataBytes: 1024 * 1024 })
    const wideClient = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(new Map([[rootIdText, wideSealed]]), []),
      store: tightStore,
    })
    try {
      const lastTargetPolicy = frozenSelectionPolicy(false, [
        { kind: 'file', id: makeNodeId(86, 11), selected: true },
      ])
      const discovered = await collectDiscovery(fixture.descriptor, wideClient, lastTargetPolicy)
      expect(discovered.map(item => item.relativePath.join('/'))).toEqual(['file-11.bin'])
      expect(tightStore.loadDirectory(rootIdText)).toBeUndefined()
    } finally {
      wideClient.close()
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
    const aliasedSubIdText = encodeBase64Url(aliasedSubId)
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
          [{ kind: 'directory', id: aliasedSubId, name: 'SharedSub' }],
        ]),
      ],
      [
        aliasedSubIdText,
        await sealPages(fixture, aliasedSubId, signedCatalogIdentity(0x86), [
          [{ kind: 'file', id: keepFileId, name: 'keep.txt', expectedSize: 512n }],
        ]),
      ],
      [
        selectedIdText,
        await sealPages(fixture, selectedId, signedCatalogIdentity(0x85), [
          [{ kind: 'directory', id: aliasedSubId, name: 'SharedSub' }],
        ]),
      ],
    ])
    const sharedStore = new MemoryCatalogPageStore()
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, [], protocolFailures),
      store: sharedStore,
    })
    const committedFailures: unknown[] = []
    const committedClient = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, [], committedFailures),
      store: sharedStore,
    })

    try {
      const browse = client.createBrowseSession()
      const rootPage = await browse.browsePage(rootId, 0)
      await browse.browsePage(unselectedId, 0)
      const sharedSubPage = await browse.browsePage(aliasedSubId, 0)
      browse.cancel()
      expect(browse.peekCachedPage(rootId, 0)).toBeDefined()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeDefined()
      expect(browse.peekCachedPage(aliasedSubId, 0)).toBeDefined()

      const selectedEntry = rootPage.entries.find(entry => entry.idText === selectedIdText)!
      const keepEntry = sharedSubPage.entries.find(entry => entry.idText === encodeBase64Url(keepFileId))!

      // 1. Unselected branch runs guided first and traverses SharedSub; selected branch commits via
      //    loadDirectory and detects the cross-boundary alias inside discoverSelectedDirectory.
      const policy = new SelectionPolicy(false)
      policy.set(selectedEntry, [rootIdText], true)
      policy.set(keepEntry, [rootIdText, unselectedIdText, aliasedSubIdText], true)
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
      // Share-wide browse invalidation clears poisoned uncommitted pages from root, Unselected, and SharedSub.
      expect(browse.peekCachedPage(rootId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(unselectedId, 0)).toBeUndefined()
      expect(browse.peekCachedPage(aliasedSubId, 0)).toBeUndefined()

      // 2. Now that selectedId is already committed in sharedStore (owning SharedSub), scanning
      //    unselectedId on a fresh client catches the cross-boundary alias immediately via
      //    store.nodeOwner without waiting to scan selectedId.
      const committedBrowse = committedClient.createBrowseSession()
      await committedBrowse.browsePage(unselectedId, 0)
      committedBrowse.cancel()
      expect(committedBrowse.peekCachedPage(unselectedId, 0)).toBeDefined()
      const committedScanPolicy = new SelectionPolicy(false)
      committedScanPolicy.set(keepEntry, [rootIdText, unselectedIdText, aliasedSubIdText], true)
      const missingTarget = makeFileEntry(82, 99, 'missing.bin')
      committedScanPolicy.set(missingTarget, [rootIdText, selectedIdText], true)
      const committedFailedDirs: string[] = []
      await expect(
        collectDiscovery(fixture.descriptor, committedClient, committedScanPolicy.snapshot(), [], new AbortController().signal, {
          onDirectoryFailed: id => committedFailedDirs.push(id),
        }),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(committedFailures).toHaveLength(1)
      expect(committedFailures[0]).toBeInstanceOf(CatalogProtocolError)
      expect(committedFailedDirs).toEqual([unselectedIdText])
      expect(committedBrowse.peekCachedPage(unselectedId, 0)).toBeUndefined()

      // 3. When a directory commits concurrently after an unselected sibling already claimed the
      //    aliased node in the same discovery session, scanning the committed directory via
      //    scanCommitted still triggers failProtocol and clears uncommitted browse caches.
      const raceFailures: unknown[] = []
      const raceClient = new CatalogClient({
        descriptor: fixture.descriptor,
        operations: makeWireOperations(sealedByDir, [], raceFailures),
        store: new MemoryCatalogPageStore(),
      })
      try {
        const raceBrowse = raceClient.createBrowseSession()
        await raceBrowse.browsePage(unselectedId, 0)
        raceBrowse.cancel()
        const session = raceClient.createDiscoverySession()
        await session.scanDirectoryUnordered(unselectedId, (page, ownership) => {
          for (const entry of page.entries) {
            ownership.claimEntry(entry)
          }
          return 'stop'
        })
        await raceClient.loadDirectory(selectedId)
        expect(raceBrowse.peekCachedPage(unselectedId, 0)).toBeDefined()
        await expect(
          session.scanDirectoryUnordered(selectedId, () => 'continue'),
        ).rejects.toSatisfy(
          error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
        )
        expect(raceFailures).toHaveLength(1)
        expect(raceFailures[0]).toBeInstanceOf(CatalogProtocolError)
        expect(raceBrowse.peekCachedPage(unselectedId, 0)).toBeUndefined()
      } finally {
        raceClient.close()
      }

      // 4. Public failProtocol escape hatch is gone, and discovery sessions reject cleanly after close.
      expect('failProtocol' in client).toBe(false)
      const closedSession = client.createDiscoverySession()
      client.close()
      await expect(
        closedSession.scanDirectoryUnordered(unselectedId, () => 'continue'),
      ).rejects.toBeInstanceOf(CatalogClientError)
      await expect(
        closedSession.loadDirectory(selectedId),
      ).rejects.toBeInstanceOf(CatalogClientError)
      expect(protocolFailures).toHaveLength(1)
    } finally {
      committedClient.close()
      client.close()
      fixture.close()
    }
  })
})
