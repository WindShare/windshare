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
  type DiscoveryOptions,
  type MissingSelectionTarget,
} from '../../src/transfer/discovery'
import { catalogCapacityReason } from '../../src/transfer/fault'
import {
  discoveryPathHintsForArtifact,
  policyFromSelectionSpec,
  selectionForResume,
  selectionSpecFromPolicy,
} from '../../src/transfer/selection'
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
  bytes[3] = (index >> 16) & 0xff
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
  options?: DiscoveryOptions,
): Promise<DiscoveredItem[]> {
  const items: DiscoveredItem[] = []
  for await (const item of discoverSelection(descriptor, catalog, selection, rootPath, signal, callbacks, options)) {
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

function makeFileEntry(group: number, index: number, name: string, expectedSize = 1_024n): Extract<CatalogEntry, { kind: 'file' }> {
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
  return frozenSelectionPolicy(false, rules.map(rule => ({
    kind: rule.kind, id: rule.entry.id, selected: true, parentAncestry: rule.ancestry,
  })))
}

describe('path-hinted cold resume resolution with real CatalogClient', () => {
  it.each([false, true])('resumes one file without an artifact path (defaultSelected=%s)', async defaultSelected => {
    const fixture = createSignedCatalogFixture()
    const { descriptor } = fixture
    const { syntheticRoot, syntheticRootId, shareInstanceId } = descriptor
    const parent = makeDirEntry(43, 1, 'photos')
    const unrelated = makeDirEntry(44, 1, 'archive')
    const file = makeFileEntry(45, 1, 'cover.jpg')
    const pages = new Map([
      [syntheticRootId, await sealPages(fixture, syntheticRoot, signedCatalogIdentity(0x63), [[parent]])],
      [parent.idText, await sealPages(fixture, parent.id, signedCatalogIdentity(0x64), [[unrelated], [file]])],
    ])
    const client = new CatalogClient({
      descriptor,
      operations: makeWireOperations(pages, []),
      store: new MemoryCatalogPageStore(),
    })
    try {
      const draft = new SelectionPolicy(defaultSelected)
      if (defaultSelected) draft.set(parent, [syntheticRootId], false)
      draft.set(file, [syntheticRootId, parent.idText], true)
      const selection = draft.snapshot()
      const spec = selectionSpecFromPolicy(shareInstanceId, syntheticRootId, selection)
      const restored = policyFromSelectionSpec(structuredClone(selectionForResume(spec, selection)))
      const failures: unknown[] = []
      // Only the target's parent fits. Claiming its unrelated child would exhaust the budget before page two.
      const items = await collectDiscovery(descriptor, client, restored, [], new AbortController().signal,
        { onDirectoryFailed: (_, error) => failures.push(error) }, { maxUnselectedDirectories: 1 })
      expect(failures).toEqual([])
      expect(items.map(item => item.relativePath)).toEqual([['photos', 'cover.jpg']])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('resumes two files without charging unrelated folders against either discovery budget', async () => {
    const fixture = createSignedCatalogFixture()
    const { descriptor } = fixture
    const { syntheticRoot, syntheticRootId, shareInstanceId } = descriptor
    const parent = makeDirEntry(40, 1, 'z-photos')
    const unrelated = Array.from({ length: 5 }, (_, index) => makeDirEntry(41, index, 'a-' + index))
    const files = [makeFileEntry(42, 1, 'a.jpg'), makeFileEntry(42, 2, 'b.jpg')]
    const pages = new Map([
      [syntheticRootId, await sealPages(fixture, syntheticRoot, signedCatalogIdentity(0x61), [unrelated, [parent]])],
      [parent.idText, await sealPages(fixture, parent.id, signedCatalogIdentity(0x62), [files])],
    ])
    const fetched: string[] = []
    const client = new CatalogClient({
      descriptor,
      operations: makeWireOperations(pages, fetched),
      store: new MemoryCatalogPageStore(),
      // Only the common parent and two files fit. A blind root scan runs out on page zero.
      discoveryLimits: { maxClaimedNodes: 3 },
    })
    try {
      const draft = new SelectionPolicy(false)
      for (const file of files) draft.set(file, [syntheticRootId, parent.idText], true)
      const selection = draft.snapshot()
      const spec = selectionSpecFromPolicy(shareInstanceId, syntheticRootId, selection)
      const restored = policyFromSelectionSpec(structuredClone(selectionForResume(spec, selection)))
      const failures: unknown[] = []
      const items = await collectDiscovery(descriptor, client, restored, [parent.name], new AbortController().signal,
        { onDirectoryFailed: (_, error) => failures.push(error) }, { maxUnselectedDirectories: 1 })
      expect(failures).toEqual([])
      expect(items.map(item => item.relativePath)).toEqual([['a.jpg'], ['b.jpg']])
      expect(fetched).toEqual([`${syntheticRootId}#0`, `${syntheticRootId}#1`, `${parent.idText}#0`])
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('resolves cold single-file and single-folder resumes via findEntry without traversing preceding sibling folders', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const photosId = makeNodeId(10, 1)
    const photosIdText = encodeBase64Url(photosId)
    const tripId = makeNodeId(10, 2)
    const tripIdText = encodeBase64Url(tripId)
    const coverId = makeNodeId(10, 3)
    const coverIdText = encodeBase64Url(coverId)
    const excludedId = makeNodeId(10, 4)
    const excludedIdText = encodeBase64Url(excludedId)

    const siblingEntries: SignedCatalogEntryInput[] = Array.from({ length: 16 }, (_, idx) => ({
      kind: 'directory',
      id: makeNodeId(11, idx),
      name: `a-folder-${String(idx).padStart(3, '0')}`,
    }))
    const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x11), [
          siblingEntries.slice(0, 8),
          [...siblingEntries.slice(8), { kind: 'directory', id: photosId, name: 'z-photos' }],
        ]),
      ],
      [
        photosIdText,
        await sealPages(fixture, photosId, signedCatalogIdentity(0x12), [
          [{ kind: 'directory', id: tripId, name: 'trip' }],
        ]),
      ],
      [
        tripIdText,
        await sealPages(fixture, tripId, signedCatalogIdentity(0x13), [[
          { kind: 'file', id: coverId, name: 'cover.jpg', expectedSize: 2_048n },
          { kind: 'file', id: excludedId, name: 'skip.tmp', expectedSize: 64n },
        ]]),
      ],
    ])
    // Note: none of `a-folder-*` exist in `sealedByDir`; any attempt to descend into them fails the test.
    const fetchedWirePages: string[] = []
    const store = new MemoryCatalogPageStore()
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, fetchedWirePages),
      store,
      discoveryLimits: { maxClaimedNodes: 4 },
    })

    try {
      // 1. Cold resumed single-file selection (no ancestry hints, only persisted artifact path).
      const resumedFileSelection = policyFromSelectionSpec({
        shareInstance: fixture.descriptor.shareInstanceId,
        syntheticRoot: rootIdText,
        defaultSelected: false,
        rules: [{ kind: 'file', id: coverIdText, selected: true }],
      })
      const fileHints = discoveryPathHintsForArtifact(resumedFileSelection, {
        kind: 'original-file',
        name: 'cover.jpg',
        rootPath: ['z-photos', 'trip'],
        singleFileId: coverIdText,
        singleFilePath: ['z-photos', 'trip', 'cover.jpg'],
        singleFileSize: 2_048n,
      })
      const fileItems = await collectDiscovery(
        fixture.descriptor,
        client,
        resumedFileSelection,
        ['z-photos', 'trip'],
        new AbortController().signal,
        {},
        { pathHints: fileHints },
      )
      expect(fileItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual(['file:cover.jpg'])
      expect(fetchedWirePages).toEqual([
        `${rootIdText}#0`,
        `${rootIdText}#1`,
        `${photosIdText}#0`,
        `${tripIdText}#0`,
      ])
      expect(store.loadDirectory(rootIdText)).toBeUndefined()
      expect(store.loadDirectory(photosIdText)).toBeUndefined()
      expect(store.loadDirectory(tripIdText)).toBeUndefined()

      // 2. Cold resumed single-folder selection with an exclusion inside the folder.
      const folderStore = new MemoryCatalogPageStore()
      const folderFetches: string[] = []
      const folderClient = new CatalogClient({
        descriptor: fixture.descriptor,
        operations: makeWireOperations(sealedByDir, folderFetches),
        store: folderStore,
        discoveryLimits: { maxClaimedNodes: 4 },
      })
      try {
        const resumedFolderSelection = policyFromSelectionSpec({
          shareInstance: fixture.descriptor.shareInstanceId,
          syntheticRoot: rootIdText,
          defaultSelected: false,
          rules: [
            { kind: 'directory', id: tripIdText, selected: true },
            { kind: 'file', id: excludedIdText, selected: false },
          ],
        })
        const folderHints = discoveryPathHintsForArtifact(resumedFolderSelection, {
          kind: 'directory-tree',
          name: 'trip',
          rootPath: ['z-photos', 'trip'],
        })
        const folderItems = await collectDiscovery(
          fixture.descriptor,
          folderClient,
          resumedFolderSelection,
          ['z-photos', 'trip'],
          new AbortController().signal,
          {},
          { pathHints: folderHints },
        )
        expect(folderItems.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual([
          'directory:',
          'file:cover.jpg',
        ])
        expect(folderFetches).toEqual([
          `${rootIdText}#0`,
          `${rootIdText}#1`,
          `${photosIdText}#0`,
          `${tripIdText}#0`,
        ])
        expect(folderStore.loadDirectory(photosIdText)).toBeUndefined()
        expect(folderStore.loadDirectory(tripIdText)).toBeDefined()
      } finally {
        folderClient.close()
      }
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('falls back cleanly when a path hint is stale or points at a replaced file ID, and fails protocol on aliased pages', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const oldDirId = makeNodeId(12, 1)
    const oldDirIdText = encodeBase64Url(oldDirId)
    const archiveId = makeNodeId(12, 2)
    const archiveIdText = encodeBase64Url(archiveId)
    const targetId = makeNodeId(12, 3)
    const targetIdText = encodeBase64Url(targetId)
    const replacementId = makeNodeId(12, 4)

    const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x21), [[
          { kind: 'directory', id: archiveId, name: 'archive' },
          { kind: 'directory', id: oldDirId, name: 'photos' },
        ]]),
      ],
      [
        oldDirIdText,
        await sealPages(fixture, oldDirId, signedCatalogIdentity(0x22), [[
          // Same name at the old path, but a different file ID.
          { kind: 'file', id: replacementId, name: 'target.bin', expectedSize: 512n },
        ]]),
      ],
      [
        archiveIdText,
        await sealPages(fixture, archiveId, signedCatalogIdentity(0x23), [[
          { kind: 'file', id: targetId, name: 'target.bin', expectedSize: 256n },
        ]]),
      ],
    ])
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, []),
      store: new MemoryCatalogPageStore(),
    })

    try {
      const selection = frozenSelectionPolicy(false, [{ kind: 'file', id: targetId.slice(), selected: true }])
      const discovered = await collectDiscovery(
        fixture.descriptor,
        client,
        selection,
        [],
        new AbortController().signal,
        {},
        { pathHints: [{ kind: 'file', idText: targetIdText, sourcePath: ['photos', 'target.bin'] }] },
      )
      expect(discovered.map(item => `${item.kind}:${item.sourcePath.join('/')}`)).toEqual(['file:archive/target.bin'])
    } finally {
      client.close()
    }

    // Cross-store alias on the matched page during path-hint lookup triggers failProtocol immediately.
    const protocolFailures: unknown[] = []
    const aliasedStore = new MemoryCatalogPageStore()
    const aliasedSealed = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x24), [[
          { kind: 'directory', id: archiveId, name: 'archive' },
          { kind: 'directory', id: oldDirId, name: 'photos' },
        ]]),
      ],
      [
        archiveIdText,
        await sealPages(fixture, archiveId, signedCatalogIdentity(0x25), [[
          { kind: 'file', id: replacementId, name: 'owned.bin', expectedSize: 64n },
        ]]),
      ],
      [
        oldDirIdText,
        await sealPages(fixture, oldDirId, signedCatalogIdentity(0x26), [[
          { kind: 'file', id: replacementId, name: 'alias.bin', expectedSize: 64n },
          { kind: 'file', id: targetId, name: 'target.bin', expectedSize: 256n },
        ]]),
      ],
    ])
    const aliasedClient = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(aliasedSealed, [], protocolFailures),
      store: aliasedStore,
    })
    try {
      await aliasedClient.loadDirectory(archiveId)
      const selection = frozenSelectionPolicy(false, [{ kind: 'file', id: targetId.slice(), selected: true }])
      await expect(
        collectDiscovery(
          fixture.descriptor,
          aliasedClient,
          selection,
          [],
          new AbortController().signal,
          {},
          { pathHints: [{ kind: 'file', idText: targetIdText, sourcePath: ['photos', 'target.bin'] }] },
        ),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      aliasedClient.close()
      fixture.close()
    }
  })
})

describe('guided sibling deferral and stale-hint rescan safety', () => {
  it('skips claiming and retaining unhinted sibling folders during cold guided scans, including 16,384 preceding folders', async () => {
    const shareInstance = makeNodeId(20, 1)
    const rootId = makeNodeId(20, 2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const folderCount = 16_384
    const pageSize = 256
    const pages: CatalogPage[] = []
    const rootGen = makeNodeId(20, 3)
    const totalPages = folderCount / pageSize + 1
    for (let pageIndex = 0; pageIndex < folderCount / pageSize; pageIndex += 1) {
      const entries: CatalogEntry[] = []
      for (let offset = 0; offset < pageSize; offset += 1) {
        const idx = pageIndex * pageSize + offset
        entries.push(makeDirEntry(21, idx, `dir-${String(idx).padStart(5, '0')}`))
      }
      pages.push(makeMockPage(shareInstance, rootId, rootGen, pageIndex, totalPages, entries))
    }
    const targetFile = makeFileEntry(22, 1, 'z-target.bin', 4_096n)
    pages.push(makeMockPage(shareInstance, rootId, rootGen, totalPages - 1, totalPages, [targetFile]))

    const claimed: string[] = []
    const completedDirs: string[] = []
    const catalog: DiscoveryCatalog = {
      createDiscoverySession: () => ({
        loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
        page: async () => { throw new Error('unexpected page') },
        findEntry: async () => { throw new Error('unexpected findEntry') },
        completeDirectoryScan: (dirIdText) => { completedDirs.push(dirIdText) },
        scanDirectoryUnordered: async (_dirId, onPage) => {
          for (const page of pages) {
            const action = onPage(page, {
              claimEntry: (entry) => { claimed.push(`${entry.kind}:${entry.idText}`) },
            })
            if (action === 'stop') return
          }
        },
      }),
    }

    const policy = new SelectionPolicy(false)
    policy.set(targetFile, [rootIdText], true)
    // Even with a tight unselected directory cap of 8, guided scanning skips all 16,384 sibling folders.
    const items = await collectDiscovery(
      descriptor,
      catalog,
      policy.snapshot(),
      [],
      new AbortController().signal,
      {},
      { maxUnselectedDirectories: 8 },
    )
    expect(items.map(item => `${item.kind}:${item.relativePath.join('/')}`)).toEqual(['file:z-target.bin'])
    expect(claimed).toEqual([`file:${targetFile.idText}`])
    expect(completedDirs).toEqual([rootIdText])
  })

  it('rescans skipped unhinted siblings on stale hints without re-emitting earlier matches and preserves sibling-name checks', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const actualDir = makeDirEntry(23, 1, 'a-actual')
    const keptFile = makeFileEntry(23, 2, 'b-kept.txt', 100n)
    const staleDir = makeDirEntry(23, 3, 'c-stale')
    const movedFile = makeFileEntry(23, 4, 'moved.txt', 200n)

    const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x31), [[
          { kind: 'directory', id: actualDir.id, name: actualDir.name },
          { kind: 'file', id: keptFile.id, name: keptFile.name, expectedSize: keptFile.expectedSize },
          { kind: 'directory', id: staleDir.id, name: staleDir.name },
        ]]),
      ],
      [
        staleDir.idText,
        await sealPages(fixture, staleDir.id, signedCatalogIdentity(0x32), [[]]),
      ],
      [
        actualDir.idText,
        await sealPages(fixture, actualDir.id, signedCatalogIdentity(0x33), [[
          { kind: 'file', id: movedFile.id, name: movedFile.name, expectedSize: movedFile.expectedSize },
        ]]),
      ],
    ])
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, []),
      store: new MemoryCatalogPageStore(),
    })
    try {
      const policy = makeStaleHintPolicy([
        { kind: 'file', entry: keptFile, ancestry: [rootIdText] },
        { kind: 'file', entry: movedFile, ancestry: [rootIdText, staleDir.idText] },
      ])
      const spec = selectionSpecFromPolicy(fixture.descriptor.shareInstanceId, rootIdText, policy)
      const resumed = policyFromSelectionSpec(structuredClone(selectionForResume(spec, policy)))
      const discoveredCallbacks: string[] = []
      const items = await collectDiscovery(
        fixture.descriptor,
        client,
        resumed,
        [],
        new AbortController().signal,
        { onFileDiscovered: file => discoveredCallbacks.push(file.sourcePath.join('/')) },
      )
      expect(items.map(item => `${item.kind}:${item.sourcePath.join('/')}`)).toEqual([
        'file:b-kept.txt',
        'file:a-actual/moved.txt',
      ])
      expect(discoveredCallbacks).toEqual(['b-kept.txt', 'a-actual/moved.txt'])
    } finally {
      client.close()
    }

    // Cross-page portable sibling name collision between a hinted directory on page 0
    // and an unhinted directory on page 1 is still caught on fallback rescan.
    const upperDir = makeDirEntry(24, 1, 'Docs')
    const skippedSibling = makeDirEntry(24, 2, 'a-other')
    const lowerDir = makeDirEntry(24, 3, 'docs')
    const protocolFailures: unknown[] = []
    const collidingSealed = new Map<string, readonly SealedCatalogPage[]>([
      [
        rootIdText,
        await sealPages(fixture, rootId, signedCatalogIdentity(0x34), [
          [
            { kind: 'directory', id: upperDir.id, name: upperDir.name },
            { kind: 'directory', id: skippedSibling.id, name: skippedSibling.name },
          ],
          [
            { kind: 'directory', id: lowerDir.id, name: lowerDir.name },
          ],
        ]),
      ],
      [
        upperDir.idText,
        await sealPages(fixture, upperDir.id, signedCatalogIdentity(0x35), [[]]),
      ],
    ])
    const collidingClient = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(collidingSealed, [], protocolFailures),
      store: new MemoryCatalogPageStore(),
    })
    try {
      const staleCollisionPolicy = makeStaleHintPolicy([
        { kind: 'file', entry: movedFile, ancestry: [rootIdText, upperDir.idText] },
      ])
      await expect(
        collectDiscovery(fixture.descriptor, collidingClient, staleCollisionPolicy),
      ).rejects.toSatisfy(
        error => error instanceof CatalogClientError && error.cause instanceof CatalogProtocolError,
      )
      expect(protocolFailures).toHaveLength(1)
      expect(protocolFailures[0]).toBeInstanceOf(CatalogProtocolError)
    } finally {
      collidingClient.close()
      fixture.close()
    }
  })
})

describe('bounded unhinted fallback traversal and ownership ceilings', () => {
  it('halts cleanly with browser-catalog-limit when session ownership or traversal limits saturate without calling failProtocol', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const missingFileId = makeNodeId(30, 999)
    const rootEntries: SignedCatalogEntryInput[] = Array.from({ length: 12 }, (_, idx) => ({
      kind: 'directory',
      id: makeNodeId(31, idx),
      name: `dir-${String(idx).padStart(2, '0')}`,
    }))
    const sealedByDir = new Map<string, readonly SealedCatalogPage[]>([
      [rootIdText, await sealPages(fixture, rootId, signedCatalogIdentity(0x41), [rootEntries])],
    ])
    const protocolFailures: unknown[] = []
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: makeWireOperations(sealedByDir, [], protocolFailures),
      store: new MemoryCatalogPageStore(),
      discoveryLimits: { maxClaimedNodes: 5 },
    })

    try {
      const policy = frozenSelectionPolicy(false, [{ kind: 'file', id: missingFileId, selected: true }])
      const failed: unknown[] = []
      let unmatched: readonly MissingSelectionTarget[] | undefined
      const items = await collectDiscovery(
        fixture.descriptor,
        client,
        policy,
        [],
        new AbortController().signal,
        {
          onDirectoryFailed: (_id, error) => failed.push(error),
          onUnmatchedTargets: targets => { unmatched = targets },
        },
      )
      expect(items).toEqual([])
      expect(protocolFailures).toEqual([])
      expect(unmatched).toBeUndefined()
      expect(failed).toHaveLength(1)
      expect(failed[0]).toBeInstanceOf(CatalogPageStoreError)
      expect(catalogCapacityReason(failed[0])).toBe('browser-catalog-limit')
      expect((failed[0] as CatalogPageStoreError).storeExhausted).toBe(true)
      // Client remains open (not poisoned by failProtocol).
      const browse = client.createBrowseSession()
      await expect(browse.browsePage(rootId, 0)).resolves.toBeDefined()
      browse.cancel()
    } finally {
      client.close()
      fixture.close()
    }

    // Even when ownership bookkeeping is disabled (mock session), discovery's own unselected directory cap halts cleanly.
    const shareInstance = makeNodeId(32, 1)
    const mockRootId = makeNodeId(32, 2)
    const mockRootIdText = encodeBase64Url(mockRootId)
    const mockDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: mockRootId,
      syntheticRootId: mockRootIdText,
    }) as unknown as ShareDescriptor
    const mockRootPage = makeMockPage(
      shareInstance,
      mockRootId,
      makeNodeId(32, 3),
      0,
      1,
      Array.from({ length: 12 }, (_, idx) => makeDirEntry(33, idx, `sub-${String(idx).padStart(2, '0')}`)),
    )
    const noopCatalog = mockDiscoveryCatalog({
      loadDirectory: async () => { throw new Error('unexpected loadDirectory') },
      page: async () => { throw new Error('unexpected page') },
      scanDirectoryUnordered: async (_dirId, onPage) => { onPage(mockRootPage) },
    })
    const mockFailed: unknown[] = []
    let mockUnmatched: readonly MissingSelectionTarget[] | undefined
    await collectDiscovery(
      mockDescriptor,
      noopCatalog,
      frozenSelectionPolicy(false, [{ kind: 'file', id: missingFileId, selected: true }]),
      [],
      new AbortController().signal,
      {
        onDirectoryFailed: (_id, error) => mockFailed.push(error),
        onUnmatchedTargets: targets => { mockUnmatched = targets },
      },
      { maxUnselectedDirectories: 5 },
    )
    expect(mockUnmatched).toBeUndefined()
    expect(mockFailed).toHaveLength(1)
    expect(catalogCapacityReason(mockFailed[0])).toBe('browser-catalog-limit')
    expect((mockFailed[0] as CatalogPageStoreError).storeExhausted).toBe(true)
  })

  it('uses left-to-right LIFO DFS in unhinted fallback so multi-level trees keep frontier depth-bounded and does not cap selected full-tree downloads', async () => {
    const shareInstance = makeNodeId(40, 1)
    const rootId = makeNodeId(40, 2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const d0 = makeDirEntry(41, 0, 'd0')
    const d1 = makeDirEntry(41, 1, 'd1')
    const d0a = makeDirEntry(42, 0, 'd0a')
    const d0b = makeDirEntry(42, 1, 'd0b')
    const target = makeFileEntry(43, 0, 'target.bin', 64n)

    const pagesByDir = new Map<string, CatalogPage>([
      [rootIdText, makeMockPage(shareInstance, rootId, makeNodeId(44, 1), 0, 1, [d0, d1])],
      [d0.idText, makeMockPage(shareInstance, d0.id, makeNodeId(44, 2), 0, 1, [d0a, d0b])],
      [d0a.idText, makeMockPage(shareInstance, d0a.id, makeNodeId(44, 3), 0, 1, [])],
      [d0b.idText, makeMockPage(shareInstance, d0b.id, makeNodeId(44, 4), 0, 1, [])],
      [d1.idText, makeMockPage(shareInstance, d1.id, makeNodeId(44, 5), 0, 1, [target])],
    ])
    const visitOrder: string[] = []
    const catalog = mockDiscoveryCatalog({
      loadDirectory: async (dirId) => {
        const key = encodeBase64Url(dirId)
        const page = pagesByDir.get(key)!
        return Object.freeze({
          directoryId: page.directoryId,
          directoryIdText: key,
          generation: page.generation,
          generationText: page.generationText,
          pageCount: 1,
          entryCount: page.entries.length,
          omittedCount: 0n,
          terminalCommitment: new Uint8Array(32),
        })
      },
      page: async (dir) => pagesByDir.get(dir.directoryIdText)!,
      scanDirectoryUnordered: async (dirId, onPage) => {
        const key = encodeBase64Url(dirId)
        visitOrder.push(key)
        onPage(pagesByDir.get(key)!)
      },
    })

    const unhintedPolicy = frozenSelectionPolicy(false, [{ kind: 'file', id: target.id.slice(), selected: true }])
    const items = await collectDiscovery(descriptor, catalog, unhintedPolicy)
    expect(items.map(item => `${item.kind}:${item.sourcePath.join('/')}`)).toEqual(['file:d1/target.bin'])
    // DFS explores d0's children (d0a, d0b) before moving to d1, rather than buffering an entire BFS level.
    expect(visitOrder).toEqual([rootIdText, d0.idText, d0a.idText, d0b.idText, d1.idText])

    // Selected whole-share downloads remain governed by MemoryCatalogPageStore, not maxUnselectedDirectories.
    const wholeItems = await collectDiscovery(
      descriptor,
      catalog,
      new SelectionPolicy(true).snapshot(),
      [],
      new AbortController().signal,
      {},
      { maxUnselectedDirectories: 1 },
    )
    expect(wholeItems.filter(item => item.kind === 'file').map(item => item.sourcePath.join('/'))).toEqual([
      'd1/target.bin',
    ])
  })
})
