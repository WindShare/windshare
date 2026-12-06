import { describe, expect, it } from 'vitest'
import { CatalogClient, CatalogClientError } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from '../catalog/signed-catalog-fixture'

interface FileSpec {
  readonly seed: number
  readonly name: string
  readonly size: bigint
}

function makeId(seed: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(16)
  bytes[0] = seed & 0xff
  bytes[1] = (seed >> 8) & 0xff
  bytes[15] = 1
  return bytes
}

function makeFileEntry(spec: FileSpec): Extract<CatalogEntry, { kind: 'file' }> {
  const id = makeId(spec.seed)
  return Object.freeze({
    kind: 'file',
    id,
    idText: encodeBase64Url(id),
    name: spec.name,
    expectedSize: spec.size,
  })
}

function makeSyntheticPages(
  shareInstance: Uint8Array<ArrayBuffer>,
  directoryId: Uint8Array<ArrayBuffer>,
  generationSeed: number,
  rawPages: readonly (readonly Extract<CatalogEntry, { kind: 'file' }>[])[],
): readonly CatalogPage[] {
  const directoryIdText = encodeBase64Url(directoryId)
  const generation = makeId(generationSeed)
  const generationText = encodeBase64Url(generation)
  return rawPages.map((entries, pageIndex) => Object.freeze({
    shareInstance,
    directoryId,
    directoryIdText,
    generation,
    generationText,
    pageIndex,
    pageCount: rawPages.length,
    terminal: pageIndex === rawPages.length - 1,
    previousCommitment: new Uint8Array(32),
    entries: Object.freeze(entries),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 64,
  }))
}

async function sealGenerationPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  rawPages: readonly (readonly FileSpec[])[],
): Promise<readonly SealedCatalogPage[]> {
  const sealed: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < rawPages.length; pageIndex += 1) {
    const page = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount: rawPages.length,
      previousCommitment,
      omittedCount: 0n,
      entries: rawPages[pageIndex]!.map(spec => ({
        kind: 'file' as const,
        id: makeId(spec.seed),
        name: spec.name,
        expectedSize: spec.size,
      })),
    })
    sealed.push(page)
    previousCommitment = page.commitment
  }
  return sealed
}

describe('selection shape probing generation consistency', () => {
  it('retries cleanly on G2 without mixing G1 cached pages or skipping G2 pages', async () => {
    const shareInstance = makeId(1)
    const rootId = makeId(2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const fileA = makeFileEntry({ seed: 10, name: 'a.bin', size: 100n })
    const fileB = makeFileEntry({ seed: 11, name: 'b.bin', size: 200n })
    const fileCGen1 = makeFileEntry({ seed: 12, name: 'c.bin', size: 300n })
    const fileCGen2 = makeFileEntry({ seed: 12, name: 'c.bin', size: 900n })
    const fileDGen2 = makeFileEntry({ seed: 13, name: 'd.bin', size: 400n })

    const gen1Pages = makeSyntheticPages(shareInstance, rootId, 201, [[fileA], [fileB], [fileCGen1]])
    const gen2Pages = makeSyntheticPages(shareInstance, rootId, 202, [[fileA], [fileB], [fileCGen2, fileDGen2]])

    const fetchedPages: string[] = []
    let cachedRoot: readonly CatalogPage[] = [gen1Pages[2]!]
    const catalog = Object.freeze({
      peekCachedPages: (dirId: Uint8Array) =>
        encodeBase64Url(dirId) === rootIdText ? cachedRoot : [],
      browsePage: async (dirId: Uint8Array, pageIndex: number) => {
        expect(encodeBase64Url(dirId)).toBe(rootIdText)
        fetchedPages.push(`g2#${pageIndex}`)
        cachedRoot = [gen2Pages[pageIndex]!]
        return gen2Pages[pageIndex]!
      },
    })

    const policy = new SelectionPolicy(false)
    policy.set(fileA, [rootIdText], true)
    policy.set(fileCGen1, [rootIdText], true)
    policy.set(fileDGen2, [rootIdText], true)

    const shape = await inspectSelectionShape(descriptor, catalog, policy.snapshot(), new AbortController().signal)
    // All three targets are resolved solely from G2 (fileC uses G2's 900n size,
    // and G2 page 2 is scanned rather than skipped by G1's scannedPages set).
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 3,
      knownBytes: 1_400n,
      complete: true,
    })
    expect(fetchedPages).toEqual(['g2#0', 'g2#0', 'g2#1', 'g2#2'])
  })

  it('drops stale G1 cached entries when a selected target no longer exists in G2', async () => {
    const shareInstance = makeId(1)
    const rootId = makeId(2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const fileA = makeFileEntry({ seed: 20, name: 'a.bin', size: 128n })
    const fileRemoved = makeFileEntry({ seed: 21, name: 'removed.bin', size: 256n })
    const fileOther = makeFileEntry({ seed: 22, name: 'other.bin', size: 512n })

    const gen1Pages = makeSyntheticPages(shareInstance, rootId, 211, [[fileA], [fileRemoved]])
    const gen2Pages = makeSyntheticPages(shareInstance, rootId, 212, [[fileA], [fileOther]])

    const catalog = Object.freeze({
      peekCachedPages: (dirId: Uint8Array) =>
        encodeBase64Url(dirId) === rootIdText ? [gen1Pages[1]!] : [],
      browsePage: async (_dirId: Uint8Array, pageIndex: number) => gen2Pages[pageIndex]!,
    })

    const policy = new SelectionPolicy(false)
    policy.set(fileA, [rootIdText], true)
    policy.set(fileRemoved, [rootIdText], true)

    const shape = await inspectSelectionShape(descriptor, catalog, policy.snapshot(), new AbortController().signal)
    expect(shape).toEqual({
      kind: 'single-file',
      file: fileA,
      sourcePath: ['a.bin'],
      exactBytes: 128n,
    })
  })

  it('recovers cleanly against a real CatalogClient when evicted browse pages switch generation', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const rootIdText = fixture.descriptor.syntheticRootId
    const gen1 = signedCatalogIdentity(0x91)
    const gen2 = signedCatalogIdentity(0x92)

    const specA: FileSpec = { seed: 30, name: 'a.bin', size: 100n }
    const specB: FileSpec = { seed: 31, name: 'b.bin', size: 200n }
    const specCGen1: FileSpec = { seed: 32, name: 'c.bin', size: 300n }
    const specCGen2: FileSpec = { seed: 32, name: 'c.bin', size: 750n }

    const gen1Pages = await sealGenerationPages(fixture, rootId, gen1, [[specA], [specB], [specCGen1]])
    const gen2Pages = await sealGenerationPages(fixture, rootId, gen2, [[specA], [specB], [specCGen2]])

    let activePages = gen1Pages
    let networkFetches = 0
    const client = new CatalogClient({
      descriptor: fixture.descriptor,
      store: new MemoryCatalogPageStore(),
      // Retain at most one decoded page (~1.7 KiB each) so scrolling to page 2 evicts pages 0 and 1.
      browseCacheLimits: { maxBytes: 2_200 },
      operations: {
        fetchPage: async (request) => {
          networkFetches += 1
          return activePages[request.pageIndex]!.object
        },
      },
    })

    try {
      await client.browsePage(rootId, 0)
      await client.browsePage(rootId, 1)
      await client.browsePage(rootId, 2)
      expect(client.peekCachedPages(rootId).map(page => page.pageIndex)).toEqual([2])

      // Remote switches to G2 before selection probing falls back to evicted page 0.
      activePages = gen2Pages
      networkFetches = 0

      const policy = new SelectionPolicy(false)
      policy.set(makeFileEntry(specA), [rootIdText], true)
      policy.set(makeFileEntry(specCGen1), [rootIdText], true)

      const shape = await inspectSelectionShape(
        fixture.descriptor,
        client,
        policy.snapshot(),
        new AbortController().signal,
      )
      expect(shape).toEqual({
        kind: 'tree',
        suggestedName: 'windshare-download',
        rootPath: [],
        knownFileCount: 2,
        knownBytes: 850n,
        complete: true,
      })
      // Retry reuses G2 page 0 from CatalogBrowseCache (3 fetches total: p0, p1, p2 of G2).
      expect(networkFetches).toBe(3)
    } finally {
      client.close()
      fixture.close()
    }
  })

  it('retries cleanly when a selected multi-page directory switches generation mid-loop', async () => {
    const shareInstance = makeId(1)
    const rootId = makeId(2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const gen1Pages = makeSyntheticPages(shareInstance, rootId, 221, [
      [makeFileEntry({ seed: 40, name: 'g1-0.bin', size: 10n })],
      [makeFileEntry({ seed: 41, name: 'g1-1.bin', size: 20n })],
    ])
    const gen2Pages = makeSyntheticPages(shareInstance, rootId, 222, [
      [makeFileEntry({ seed: 42, name: 'g2-0.bin', size: 100n })],
      [makeFileEntry({ seed: 43, name: 'g2-1.bin', size: 250n })],
    ])

    let page0Calls = 0
    const catalog = Object.freeze({
      browsePage: async (_dirId: Uint8Array, pageIndex: number) => {
        if (pageIndex === 0) {
          page0Calls += 1
          return page0Calls === 1 ? gen1Pages[0]! : gen2Pages[0]!
        }
        return gen2Pages[pageIndex]!
      },
    })

    const shape = await inspectSelectionShape(
      descriptor,
      catalog,
      new SelectionPolicy(true).snapshot(),
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 2,
      knownBytes: 350n,
      complete: true,
    })
    expect(page0Calls).toBe(2)
  })

  it('fails boundedly when a directory keeps oscillating generations across retry', async () => {
    const shareInstance = makeId(1)
    const rootId = makeId(2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    let nextGenerationSeed = 230
    let browseCalls = 0
    const catalog = Object.freeze({
      browsePage: async (_dirId: Uint8Array, pageIndex: number) => {
        browseCalls += 1
        nextGenerationSeed += 1
        const pages = makeSyntheticPages(shareInstance, rootId, nextGenerationSeed, [
          [makeFileEntry({ seed: 50, name: 'a.bin', size: 10n })],
          [makeFileEntry({ seed: 51, name: 'b.bin', size: 20n })],
        ])
        return pages[pageIndex]!
      },
    })

    await expect(
      inspectSelectionShape(
        descriptor,
        catalog,
        new SelectionPolicy(true).snapshot(),
        new AbortController().signal,
      ),
    ).rejects.toBeInstanceOf(CatalogClientError)
    // Initial attempt (p0 + p1 mismatch) + 1 bounded retry (p0 + p1 mismatch).
    expect(browseCalls).toBe(4)
  })

  it('preserves zero-RTT cached probing when cached pages satisfy all selected targets', async () => {
    const shareInstance = makeId(1)
    const rootId = makeId(2)
    const rootIdText = encodeBase64Url(rootId)
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: rootIdText,
    }) as unknown as ShareDescriptor

    const target = makeFileEntry({ seed: 60, name: 'hot.bin', size: 512n })
    const gen1Pages = makeSyntheticPages(shareInstance, rootId, 241, [
      [makeFileEntry({ seed: 61, name: 'cold.bin', size: 10n })],
      [target],
    ])
    let browseCalls = 0
    const catalog = Object.freeze({
      peekCachedPages: (dirId: Uint8Array) =>
        encodeBase64Url(dirId) === rootIdText ? [gen1Pages[1]!] : [],
      browsePage: async () => {
        browseCalls += 1
        throw new Error('Should not fetch uncached pages when cached pages satisfy all targets')
      },
    })

    const policy = new SelectionPolicy(false)
    policy.set(target, [rootIdText], true)

    const shape = await inspectSelectionShape(descriptor, catalog, policy.snapshot(), new AbortController().signal)
    expect(shape).toEqual({
      kind: 'single-file',
      file: target,
      sourcePath: ['hot.bin'],
      exactBytes: 512n,
    })
    expect(browseCalls).toBe(0)
  })
})
