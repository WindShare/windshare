import { describe, expect, it } from 'vitest'
import {
  CatalogClientError,
  type CatalogClient,
  type CatalogRequestOptions,
  type CatalogScanPageVisitor,
} from '../../src/catalog/client'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../../src/catalog/records'
import { frozenSelectionPolicy, SelectionPolicy, type FrozenSelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import { createChildChainNode, createRootChainNode } from '../../src/transfer/discovery-traversal'
import { ProbeFrontier } from '../../src/transfer/probe-frontier'

interface ProbeDirSpec {
  readonly seed: number
  readonly name: string
  readonly pages: readonly (readonly ProbeNodeSpec[])[]
}

interface ProbeFileSpec {
  readonly seed: number
  readonly name: string
  readonly size: bigint
}

type ProbeNodeSpec =
  | ({ readonly kind: 'directory' } & ProbeDirSpec)
  | ({ readonly kind: 'file' } & ProbeFileSpec)

function makeId(seed: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(16)
  bytes[0] = seed & 0xff
  bytes[1] = (seed >> 8) & 0xff
  bytes[2] = (seed >> 16) & 0xff
  bytes[15] = 1
  return bytes
}

function makeBrowseTree(rootPages: readonly (readonly ProbeNodeSpec[])[]) {
  const shareInstance = makeId(1)
  const rootId = makeId(2)
  const rootIdText = encodeBase64Url(rootId)
  const directories = new Map<string, readonly CatalogPage[]>()
  const entriesBySeed = new Map<number, CatalogEntry>()
  const cachedByDir = new Map<string, CatalogPage[]>()
  const fetchedPages: string[] = []

  function buildDirectory(dirId: Uint8Array<ArrayBuffer>, rawPages: readonly (readonly ProbeNodeSpec[])[]): void {
    const dirIdText = encodeBase64Url(dirId)
    const generation = makeId(dirId[0]! + 200)
    const generationText = encodeBase64Url(generation)
    const builtPages: CatalogPage[] = rawPages.map((pageSpecs, pageIndex) => {
      const entries: CatalogEntry[] = pageSpecs.map(spec => {
        const entryId = makeId(spec.seed)
        const idText = encodeBase64Url(entryId)
        if (spec.kind === 'file') {
          const entry: CatalogEntry = Object.freeze({
            kind: 'file',
            id: entryId,
            idText,
            name: spec.name,
            expectedSize: spec.size,
          })
          entriesBySeed.set(spec.seed, entry)
          return entry
        }
        const entry: CatalogEntry = Object.freeze({
          kind: 'directory',
          id: entryId,
          idText,
          name: spec.name,
        })
        entriesBySeed.set(spec.seed, entry)
        buildDirectory(entryId, spec.pages)
        return entry
      })
      return Object.freeze({
        shareInstance,
        directoryId: dirId,
        directoryIdText: dirIdText,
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
      })
    })
    directories.set(dirIdText, builtPages)
  }

  buildDirectory(rootId, rootPages)

  const descriptor = Object.freeze({
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    syntheticRoot: rootId,
    syntheticRootId: rootIdText,
  }) as unknown as ShareDescriptor

  const browsePage = async (directoryId: Uint8Array, pageIndex: number): Promise<CatalogPage> => {
    const idText = encodeBase64Url(directoryId)
    fetchedPages.push(`${idText}#${pageIndex}`)
    const page = directories.get(idText)?.[pageIndex]
    if (page === undefined) throw new Error(`Missing page ${idText}#${pageIndex}`)
    return page
  }
  const cachedPagesFor = (directoryId: Uint8Array): readonly CatalogPage[] => {
    const idText = encodeBase64Url(directoryId)
    return Object.freeze([...(cachedByDir.get(idText) ?? [])])
  }
  const catalog: Pick<CatalogClient, 'scanDirectoryUnordered'> = Object.freeze({
    scanDirectoryUnordered: async (
      directoryId: Uint8Array,
      onPage: CatalogScanPageVisitor,
      options: CatalogRequestOptions = {},
    ) => {
      const cached = cachedPagesFor(directoryId)
      const cachedByIndex = new Map(cached.map(page => [page.pageIndex, page]))
      const delivered = new Set<number>()
      for (const page of cached) {
        options.signal?.throwIfAborted()
        delivered.add(page.pageIndex)
        if (onPage(page) === 'stop') return
      }
      if (cached.length > 0 && cached.length >= cached[0]!.pageCount) return
      const firstPage = cachedByIndex.get(0) ?? await browsePage(directoryId, 0)
      if (!delivered.has(0)) {
        delivered.add(0)
        if (onPage(firstPage) === 'stop') return
      }
      for (let pageIndex = 1; pageIndex < firstPage.pageCount; pageIndex += 1) {
        options.signal?.throwIfAborted()
        const page = cachedByIndex.get(pageIndex) ?? await browsePage(directoryId, pageIndex)
        if (delivered.has(pageIndex)) continue
        delivered.add(pageIndex)
        if (onPage(page) === 'stop') return
      }
    },
  })

  return {
    descriptor,
    catalog,
    cachedPagesFor,
    browsePage,
    rootIdText,
    fetchedPages,
    entry: (seed: number) => entriesBySeed.get(seed)!,
    seedCache: (dirIdText: string, pageIndices: readonly number[]) => {
      const pages = directories.get(dirIdText) ?? []
      cachedByDir.set(
        dirIdText,
        pageIndices.map(index => pages[index]!).filter(Boolean),
      )
    },
  }
}

function makeStaleHintPolicy(
  rules: readonly { readonly kind: 'directory' | 'file'; readonly entry: CatalogEntry; readonly ancestry: readonly string[] }[],
): FrozenSelectionPolicy {
  return frozenSelectionPolicy(false, rules.map(rule => ({
    kind: rule.kind, id: rule.entry.id, selected: true, parentAncestry: rule.ancestry,
  })))
}

function makeDriftingRootCatalog(tree: ReturnType<typeof makeBrowseTree>) {
  const gen2 = makeId(250)
  const gen2Text = encodeBase64Url(gen2)
  let liveRootReads = 0
  const catalog: Pick<CatalogClient, 'scanDirectoryUnordered'> = Object.freeze({
    scanDirectoryUnordered: async (
      directoryId: Uint8Array,
      onPage: CatalogScanPageVisitor,
      options: CatalogRequestOptions = {},
    ) => {
      if (encodeBase64Url(directoryId) !== tree.rootIdText) {
        await tree.catalog.scanDirectoryUnordered(directoryId, onPage, options)
        return
      }
      const cached = tree.cachedPagesFor(directoryId)
      const cachedByIndex = new Map(cached.map(page => [page.pageIndex, page]))
      const expectedGen = cached[0]?.generationText
      const delivered = new Set<number>()
      for (const page of cached) {
        delivered.add(page.pageIndex)
        if (onPage(page) === 'stop') return
      }
      const firstPage = cachedByIndex.get(0) ?? await tree.browsePage(directoryId, 0)
      if (!delivered.has(0)) {
        delivered.add(0)
        if (onPage(firstPage) === 'stop') return
      }
      for (let pageIndex = 1; pageIndex < firstPage.pageCount; pageIndex += 1) {
        options.signal?.throwIfAborted()
        const cachedPage = cachedByIndex.get(pageIndex)
        if (cachedPage !== undefined) {
          if (!delivered.has(pageIndex) && onPage(cachedPage) === 'stop') return
          continue
        }
        liveRootReads += 1
        const page = Object.freeze({
          ...(await tree.browsePage(directoryId, pageIndex)),
          generation: gen2,
          generationText: gen2Text,
        })
        if (expectedGen !== undefined && page.generationText !== expectedGen) {
          throw new CatalogClientError('Catalog directory switched generation within the same share instance')
        }
        if (onPage(page) === 'stop') return
      }
    },
  })
  return { catalog, liveRootReads: () => liveRootReads }
}

describe('guided probe deferral and stale-hint fallback across wide directories', () => {
  it('resolves selections inside a subfolder on a late cached page of a 50-page parent in 0 RTT', async () => {
    const homePages: ProbeNodeSpec[][] = Array.from({ length: 50 }, (_, index) => [
      { kind: 'file', seed: 1000 + index, name: `filler-${String(index).padStart(2, '0')}.txt`, size: 10n },
    ])
    homePages[45]!.push({
      kind: 'directory',
      seed: 500,
      name: 'SubFolder',
      pages: [[
        { kind: 'file', seed: 501, name: 'photo-a.jpg', size: 100n },
        { kind: 'file', seed: 502, name: 'photo-b.jpg', size: 250n },
      ]],
    })
    const tree = makeBrowseTree([[{ kind: 'directory', seed: 100, name: 'Home', pages: homePages }]])
    const home = tree.entry(100)
    const sub = tree.entry(500)
    const photoA = tree.entry(501)
    const photoB = tree.entry(502)

    tree.seedCache(tree.rootIdText, [0])
    tree.seedCache(home.idText, Array.from({ length: 39 }, (_, offset) => 7 + offset))
    tree.seedCache(sub.idText, [0])

    const policy = new SelectionPolicy(false)
    const subAncestry = [tree.rootIdText, home.idText, sub.idText]
    policy.set(photoA, subAncestry, true)
    const firstShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(firstShape).toEqual({
      kind: 'single-file',
      file: photoA,
      sourcePath: ['Home', 'SubFolder', 'photo-a.jpg'],
      exactBytes: 100n,
    })
    expect(tree.fetchedPages).toEqual([])

    policy.set(photoB, subAncestry, true)
    const multiShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(multiShape).toEqual({
      kind: 'tree',
      suggestedName: 'SubFolder',
      rootPath: ['Home', 'SubFolder'],
      knownFileCount: 2,
      knownDirectoryCount: 0,
      knownPathBytes: 42,
      knownBytes: 350n,
      complete: true,
    })
    expect(tree.fetchedPages).toEqual([])
  })

  it('defers uncached tail pages of a wide parent when opening a 2nd-level folder or selecting on page 0', async () => {
    const homePages: ProbeNodeSpec[][] = Array.from({ length: 50 }, (_, index) => [
      { kind: 'file', seed: 2000 + index, name: `item-${String(index).padStart(2, '0')}.bin`, size: 8n },
    ])
    homePages[0]!.push({
      kind: 'directory',
      seed: 600,
      name: 'SubFolder',
      pages: [[
        {
          kind: 'directory',
          seed: 601,
          name: 'DeepFolder',
          pages: [[{ kind: 'file', seed: 602, name: 'deep.txt', size: 42n }]],
        },
        { kind: 'file', seed: 603, name: 'sibling.txt', size: 15n },
      ]],
    })
    const tree = makeBrowseTree([[{ kind: 'directory', seed: 200, name: 'Home', pages: homePages }]])
    const home = tree.entry(200)
    const sub = tree.entry(600)
    const deep = tree.entry(601)
    const sibling = tree.entry(603)

    // Only page 0 and prefetched page 1 of the 50-page parent were ever loaded.
    tree.seedCache(tree.rootIdText, [0])
    tree.seedCache(home.idText, [0, 1])
    tree.seedCache(sub.idText, [0])

    // Scope navigation 2 levels deep (`Home -> SubFolder -> DeepFolder`).
    const scopePolicy = new SelectionPolicy(false)
    scopePolicy.set(deep, [tree.rootIdText, home.idText, sub.idText], true)
    const scopeShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      scopePolicy.snapshot(),
      new AbortController().signal,
    )
    expect(scopeShape).toEqual({
      kind: 'tree',
      suggestedName: 'DeepFolder',
      rootPath: ['Home', 'SubFolder', 'DeepFolder'],
      knownFileCount: 0,
      knownDirectoryCount: 1,
      knownPathBytes: 10,
      knownBytes: 0n,
      complete: false,
    })
    expect(tree.fetchedPages).toEqual([])

    // Explicit file selection inside SubFolder.
    const filePolicy = new SelectionPolicy(false)
    filePolicy.set(sibling, [tree.rootIdText, home.idText, sub.idText], true)
    const fileShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      filePolicy.snapshot(),
      new AbortController().signal,
    )
    expect(fileShape).toEqual({
      kind: 'single-file',
      file: sibling,
      sourcePath: ['Home', 'SubFolder', 'sibling.txt'],
      exactBytes: 15n,
    })
    expect(tree.fetchedPages).toEqual([])
  })

  it('defers remaining pages of a wide sibling branch once its own hinted targets are satisfied', async () => {
    const dirBPages: ProbeNodeSpec[][] = Array.from({ length: 50 }, (_, index) => [
      { kind: 'file', seed: 3000 + index, name: `b-${String(index).padStart(2, '0')}.dat`, size: 20n },
    ])
    const tree = makeBrowseTree([[
      {
        kind: 'directory',
        seed: 300,
        name: 'DirA',
        pages: [[{ kind: 'file', seed: 301, name: 'a.dat', size: 10n }]],
      },
      {
        kind: 'directory',
        seed: 302,
        name: 'DirB',
        pages: dirBPages,
      },
    ]])
    const dirA = tree.entry(300)
    const fileA = tree.entry(301)
    const dirB = tree.entry(302)
    const fileB0 = tree.entry(3000)

    tree.seedCache(tree.rootIdText, [0])
    tree.seedCache(dirA.idText, [0])
    tree.seedCache(dirB.idText, [0])

    const policy = new SelectionPolicy(false)
    policy.set(fileA, [tree.rootIdText, dirA.idText], true)
    policy.set(fileB0, [tree.rootIdText, dirB.idText], true)

    const shape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 2,
      knownDirectoryCount: 0,
      knownPathBytes: 23,
      knownBytes: 30n,
      complete: true,
    })
    expect(tree.fetchedPages).toEqual([])
  })

  it('resumes deferred parent pages as fallback when a draft ancestry hint is stale across pages', async () => {
    const tree = makeBrowseTree([
      [
        {
          kind: 'directory',
          seed: 400,
          name: 'SubFolder1',
          pages: [[{ kind: 'file', seed: 401, name: 'kept.txt', size: 50n }]],
        },
      ],
      [
        {
          kind: 'directory',
          seed: 402,
          name: 'SubFolder2',
          pages: [[{ kind: 'file', seed: 403, name: 'moved.txt', size: 75n }]],
        },
      ],
    ])
    const sub1 = tree.entry(400)
    const kept = tree.entry(401)
    const moved = tree.entry(403)

    // Single stale-hint target: must NOT falsely classify as empty.
    const singleStale = makeStaleHintPolicy([
      { kind: 'file', entry: moved, ancestry: [tree.rootIdText, sub1.idText] },
    ])
    const singleShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      singleStale,
      new AbortController().signal,
    )
    expect(singleShape).toEqual({
      kind: 'single-file',
      file: moved,
      sourcePath: ['SubFolder2', 'moved.txt'],
      exactBytes: 75n,
    })

    // Dual selection where one target matches SubFolder1 and the second has a stale hint
    // pointing to SubFolder1 while actually living in SubFolder2 on page 1: must NOT
    // misclassify the multi-file selection as single-file.
    tree.fetchedPages.length = 0
    tree.seedCache(tree.rootIdText, [0])
    tree.seedCache(sub1.idText, [0])
    const dualStale = makeStaleHintPolicy([
      { kind: 'file', entry: kept, ancestry: [tree.rootIdText, sub1.idText] },
      { kind: 'file', entry: moved, ancestry: [tree.rootIdText, sub1.idText] },
    ])
    const dualShape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      dualStale,
      new AbortController().signal,
    )
    expect(dualShape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 2,
      knownDirectoryCount: 0,
      knownPathBytes: 39,
      knownBytes: 125n,
      complete: true,
    })
  })

  it('defers tail pages of a wide selected root to resolve a hinted descendant before settling', async () => {
    const rootPages: ProbeNodeSpec[][] = Array.from({ length: 6 }, (_, index) => [
      { kind: 'file', seed: 7000 + index * 2, name: `r-${index}-a.bin`, size: 10n },
      { kind: 'file', seed: 7000 + index * 2 + 1, name: `r-${index}-b.bin`, size: 10n },
    ])
    rootPages[0]!.push({
      kind: 'directory',
      seed: 700,
      name: 'excluded-sub',
      pages: [[{ kind: 'file', seed: 701, name: 'keep.pdf', size: 99n }]],
    })
    const tree = makeBrowseTree(rootPages)
    const excludedSub = tree.entry(700)
    const keep = tree.entry(701)

    const policy = new SelectionPolicy(true)
    policy.set(excludedSub, [tree.rootIdText], false)
    policy.set(keep, [tree.rootIdText, excludedSub.idText], true)

    const shape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 3,
      knownDirectoryCount: 0,
      knownPathBytes: 39,
      knownBytes: 119n,
      complete: false,
    })
    expect(tree.fetchedPages).toEqual([`${tree.rootIdText}#0`, `${excludedSub.idText}#0`])
  })
})

describe('deferred probe resume safety, cached probing, and budget accounting', () => {
  it('completes remaining pages of a 2-4 page selected root on resume after resolving a hinted descendant', async () => {
    const rootPages: ProbeNodeSpec[][] = [
      [
        { kind: 'file', seed: 7100, name: 'r-0-a.bin', size: 10n },
        { kind: 'file', seed: 7101, name: 'r-0-b.bin', size: 20n },
        {
          kind: 'directory',
          seed: 710,
          name: 'excluded-sub',
          pages: [[{ kind: 'file', seed: 711, name: 'keep.pdf', size: 99n }]],
        },
      ],
      [
        { kind: 'file', seed: 7102, name: 'r-1-a.bin', size: 30n },
      ],
    ]
    const tree = makeBrowseTree(rootPages)
    const excludedSub = tree.entry(710)
    const keep = tree.entry(711)

    const policy = new SelectionPolicy(true)
    policy.set(excludedSub, [tree.rootIdText], false)
    policy.set(keep, [tree.rootIdText, excludedSub.idText], true)

    const shape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'tree',
      suggestedName: 'windshare-download',
      rootPath: [],
      knownFileCount: 4,
      knownDirectoryCount: 0,
      knownPathBytes: 48,
      knownBytes: 159n,
      complete: true,
    })
  })

  it('rejects immediately without cross-generation splicing if a deferred parent switches generation on fallback resume', async () => {
    const tree = makeBrowseTree([
      [
        {
          kind: 'directory',
          seed: 800,
          name: 'stale-sub',
          pages: [[]],
        },
      ],
      [
        {
          kind: 'directory',
          seed: 801,
          name: 'actual-sub',
          pages: [[{ kind: 'file', seed: 802, name: 'target.bin', size: 64n }]],
        },
      ],
    ])
    const staleSub = tree.entry(800)
    const target = tree.entry(802)
    tree.seedCache(tree.rootIdText, [0])

    // Simulate CatalogClient failing fast with CatalogClientError when a live continuation page
    // switches generation relative to cached page 0 during fallback resume.
    const drifting = makeDriftingRootCatalog(tree)
    const policy = makeStaleHintPolicy([
      { kind: 'file', entry: target, ancestry: [tree.rootIdText, staleSub.idText] },
    ])
    await expect(
      inspectSelectionShape(tree.descriptor, drifting.catalog, policy, new AbortController().signal),
    ).rejects.toBeInstanceOf(CatalogClientError)
    // Fails immediately on the first mismatched page with no retry loop.
    expect(drifting.liveRootReads()).toBe(1)
  })

  it('preserves zero-RTT cached probing when cached pages satisfy all selected targets', async () => {
    const tree = makeBrowseTree([
      [{ kind: 'file', seed: 901, name: 'cold.bin', size: 10n }],
      [{ kind: 'file', seed: 902, name: 'hot.bin', size: 512n }],
    ])
    const target = tree.entry(902)
    tree.seedCache(tree.rootIdText, [1])

    const policy = new SelectionPolicy(false)
    policy.set(target, [tree.rootIdText], true)

    const shape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      policy.snapshot(),
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'single-file',
      file: target,
      sourcePath: ['hot.bin'],
      exactBytes: 512n,
    })
    expect(tree.fetchedPages).toEqual([])
  })

  it('does not double-charge fallback budget when resuming deferred guided ancestors', async () => {
    // Four nested 2-page guided ancestors defer on page 0 before a stale hint misses at leaf d4.
    // Resuming those already-admitted ancestors must not consume the 4-directory fallback budget,
    // so four unhinted sibling directories on root page 1 still resolve cleanly.
    const tree = makeBrowseTree([
      [
        {
          kind: 'directory',
          seed: 910,
          name: 'd1',
          pages: [
            [{
              kind: 'directory',
              seed: 911,
              name: 'd2',
              pages: [
                [{
                  kind: 'directory',
                  seed: 912,
                  name: 'd3',
                  pages: [
                    [{ kind: 'directory', seed: 913, name: 'd4', pages: [[]] }],
                    [{ kind: 'file', seed: 914, name: 'd3-tail.txt', size: 1n }],
                  ],
                }],
                [{ kind: 'file', seed: 915, name: 'd2-tail.txt', size: 1n }],
              ],
            }],
            [{ kind: 'file', seed: 916, name: 'd1-tail.txt', size: 1n }],
          ],
        },
      ],
      [
        { kind: 'directory', seed: 920, name: 'sib-1', pages: [[]] },
        { kind: 'directory', seed: 921, name: 'sib-2', pages: [[]] },
        { kind: 'directory', seed: 922, name: 'sib-3', pages: [[]] },
        {
          kind: 'directory',
          seed: 923,
          name: 'sib-4',
          pages: [[{ kind: 'file', seed: 924, name: 'found.bin', size: 88n }]],
        },
      ],
    ])
    const d1 = tree.entry(910)
    const d2 = tree.entry(911)
    const d3 = tree.entry(912)
    const d4 = tree.entry(913)
    const found = tree.entry(924)

    const stalePolicy = makeStaleHintPolicy([
      { kind: 'file', entry: found, ancestry: [tree.rootIdText, d1.idText, d2.idText, d3.idText, d4.idText] },
    ])
    const shape = await inspectSelectionShape(
      tree.descriptor,
      tree.catalog,
      stalePolicy,
      new AbortController().signal,
    )
    expect(shape).toEqual({
      kind: 'single-file',
      file: found,
      sourcePath: ['sib-4', 'found.bin'],
      exactBytes: 88n,
    })
  })
})

describe('bounded offer probe candidates', () => {
  function siblings(count: number): ProbeNodeSpec[] {
    return Array.from({ length: count }, (_, index) => ({
      kind: 'directory', seed: 1000 + index, name: `dir-${index}`, pages: [[]],
    }))
  }

  it('keeps the fallback search budget and one cutoff even when thousands of siblings precede a hint', () => {
    const frontier = new ProbeFrontier()
    const root = createRootChainNode('root')
    let scheduled = 0
    for (let index = 0; index < 4096; index += 1) {
      const child = createChildChainNode(root, String(index), `dir-${index}`)
      if (frontier.schedule(child, false, false)) scheduled += 1
    }
    expect(scheduled).toBe(5)
    expect(frontier.schedule(createChildChainNode(root, 'target', 'target'), false, true)).toBe(true)
  })

  it('discards the overflow when a later hinted branch resolves the only file without extra reads', async () => {
    const tree = makeBrowseTree([
      siblings(32),
      [{
        kind: 'directory', seed: 10, name: 'photos',
        pages: [[{ kind: 'file', seed: 11, name: 'portrait.jpg', size: 12n }]],
      }],
      [{ kind: 'file', seed: 12, name: 'tail', size: 1n }],
    ])
    const photos = tree.entry(10)
    const target = tree.entry(11)
    const selection = new SelectionPolicy(false)
    selection.set(target, [tree.rootIdText, photos.idText], true)

    const shape = await inspectSelectionShape(tree.descriptor, tree.catalog, selection.snapshot(), new AbortController().signal)
    expect(shape).toEqual({
      kind: 'single-file', file: target, sourcePath: ['photos', 'portrait.jpg'], exactBytes: 12n,
    })
    expect(tree.fetchedPages).toEqual([`${tree.rootIdText}#0`, `${tree.rootIdText}#1`, `${photos.idText}#0`])
  })

  it('preserves the cutoff before deferred pages when a stale target lives in the fifth fallback folder', async () => {
    const tree = makeBrowseTree([
      [
        ...siblings(4),
        {
          kind: 'directory', seed: 10, name: 'fifth',
          pages: [[{ kind: 'file', seed: 11, name: 'missing.txt', size: 2n }]],
        },
        { kind: 'file', seed: 12, name: 'known.txt', size: 8n },
        { kind: 'directory', seed: 13, name: 'stale', pages: [[]] },
      ],
      [{ kind: 'file', seed: 14, name: 'tail', size: 1n }],
    ])
    const policy = makeStaleHintPolicy([
      { kind: 'file', entry: tree.entry(12), ancestry: [tree.rootIdText] },
      { kind: 'file', entry: tree.entry(11), ancestry: [tree.rootIdText, tree.entry(13).idText] },
    ])

    const shape = await inspectSelectionShape(tree.descriptor, tree.catalog, policy, new AbortController().signal)
    expect(shape).toMatchObject({ kind: 'tree', complete: false, knownFileCount: 1, knownBytes: 8n, rootPath: [] })
    expect(tree.fetchedPages).toEqual([
      `${tree.rootIdText}#0`, `${tree.entry(13).idText}#0`,
      ...[1000, 1001, 1002, 1003].map(seed => `${tree.entry(seed).idText}#0`),
    ])
  })

  it('includes summarized branches in the common root when an explicit target remains unresolved', async () => {
    const tree = makeBrowseTree([[{
      kind: 'directory', seed: 10, name: 'Album', pages: [[
        {
          kind: 'directory', seed: 11, name: 'A', pages: [[{
            kind: 'directory', seed: 12, name: 'actual',
            pages: [[{ kind: 'file', seed: 13, name: 'missing.jpg', size: 2n }]],
          }]],
        },
        {
          kind: 'directory', seed: 14, name: 'B',
          pages: [[...siblings(8), { kind: 'file', seed: 15, name: 'known.jpg', size: 3n }]],
        },
      ]],
    }]])
    // Guided work visits B first. A's child arrives after the cutoff under B
    // and must widen the output root without consuming another directory read.
    const album = [tree.rootIdText, tree.entry(10).idText]
    const policy = makeStaleHintPolicy([
      { kind: 'file', entry: tree.entry(13), ancestry: [...album, tree.entry(11).idText] },
      { kind: 'file', entry: tree.entry(15), ancestry: [...album, tree.entry(14).idText] },
    ])
    const shape = await inspectSelectionShape(tree.descriptor, tree.catalog, policy, new AbortController().signal)
    expect(shape).toEqual({
      kind: 'tree', complete: false, knownFileCount: 1, knownBytes: 3n, rootPath: ['Album'], suggestedName: 'Album',
      knownDirectoryCount: 0, knownPathBytes: 17,
    })
    expect(tree.fetchedPages).not.toContain(`${tree.entry(12).idText}#0`)
  })
})
