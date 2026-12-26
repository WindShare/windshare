import { assert, describe, expect, it } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import {
  planArtifactOffers,
  PORTABLE_MAX_BYTES,
  probeBrowserOutputCapabilities,
  SMALL_FILE_PORTABLE_THRESHOLD_BYTES,
} from '../../src/output/backends/contract'
import { StreamingZipWriter } from '../../src/output/zip/streaming-zip'
import { inspectSelectionShape, type SelectionShape } from '../../src/transfer/discovery'
import { makeShareFixture } from '../transfer/share-fixture'
import { createMockDownloadWindow } from './opfs-fixture'

const FILE_ENTRY = Object.freeze({
  kind: 'file' as const,
  id: new Uint8Array(16).fill(1),
  idText: 'file-1',
  name: 'video.mp4',
  expectedSize: 1024n,
})

function singleShape(bytes: bigint): SelectionShape {
  return Object.freeze({
    kind: 'single-file',
    file: Object.freeze({ ...FILE_ENTRY, expectedSize: bytes }),
    sourcePath: Object.freeze([FILE_ENTRY.name]),
    exactBytes: bytes,
  })
}

describe('artifact offer planning', () => {
  it('prefers direct portable download for small single files and OPFS for larger single files', () => {
    const fullCaps = {
      indexedDb: true,
      directoryPicker: 'available' as const,
      opfs: true,
      portable: true,
      availableStorageBytes: 10n * 1024n * 1024n * 1024n,
    }
    const smallWithOpfs = planArtifactOffers({
      epoch: 1n,
      selectionKey: 'k1',
      shape: singleShape(SMALL_FILE_PORTABLE_THRESHOLD_BYTES),
      capabilities: fullCaps,
    })
    expect(smallWithOpfs.kind).toBe('ready')
    if (smallWithOpfs.kind === 'ready') {
      expect(smallWithOpfs.primary.backend).toBe('portable')
      expect(smallWithOpfs.primary.resumeSupport).toBe('none')
      expect(smallWithOpfs.primary.recommended).toBe(true)
      expect(smallWithOpfs.alternatives.map(choice => choice.backend)).toEqual(['opfs', 'fsa'])
      expect(smallWithOpfs.alternatives.map(choice => choice.resumeSupport)).toEqual(['continuous', 'pause'])
      expect(smallWithOpfs.alternatives.every(choice => !choice.recommended)).toBe(true)
    }

    const largeWithOpfs = planArtifactOffers({
      epoch: 2n,
      selectionKey: 'k2',
      shape: singleShape(SMALL_FILE_PORTABLE_THRESHOLD_BYTES + 1n),
      capabilities: fullCaps,
    })
    expect(largeWithOpfs.kind).toBe('ready')
    if (largeWithOpfs.kind === 'ready') {
      expect(largeWithOpfs.primary.backend).toBe('opfs')
      expect(largeWithOpfs.primary.resumeSupport).toBe('continuous')
      expect(largeWithOpfs.primary.recommended).toBe(true)
      expect(largeWithOpfs.alternatives.map(choice => choice.backend)).toEqual(['portable', 'fsa'])
      expect(largeWithOpfs.alternatives.map(choice => choice.resumeSupport)).toEqual(['none', 'pause'])
    }

    const portableOnly = planArtifactOffers({
      epoch: 3n,
      selectionKey: 'k2b',
      shape: singleShape(SMALL_FILE_PORTABLE_THRESHOLD_BYTES + 1n),
      capabilities: { ...fullCaps, opfs: false, directoryPicker: 'unavailable' },
    })
    expect(portableOnly.kind).toBe('ready')
    if (portableOnly.kind === 'ready') {
      expect(portableOnly.primary.backend).toBe('portable')
      expect(portableOnly.primary.recommended).toBe(true)
    }

    const smallUnverified = planArtifactOffers({
      epoch: 4n,
      selectionKey: 'k2c',
      shape: singleShape(SMALL_FILE_PORTABLE_THRESHOLD_BYTES),
      capabilities: { ...fullCaps, directoryPicker: 'unverified' },
    })
    expect(smallUnverified.kind).toBe('ready')
    if (smallUnverified.kind === 'ready') {
      expect(smallUnverified.primary.backend).toBe('portable')
      expect(smallUnverified.alternatives.map(choice => choice.backend)).toEqual(['opfs', 'fsa'])
    }
  })

  it('reports portable-limit-exceeded when oversized file has no OPFS or FSA', () => {
    const result = planArtifactOffers({
      epoch: 1n,
      selectionKey: 'k3',
      shape: singleShape(PORTABLE_MAX_BYTES + 1n),
      capabilities: { indexedDb: false, directoryPicker: 'unavailable', opfs: false, portable: true, availableStorageBytes: null },
    })
    expect(result).toMatchObject({ kind: 'unavailable', reason: 'portable-limit-exceeded' })
  })

  it('reports storage-full when OPFS lacks quota and no fallback fits', () => {
    const result = planArtifactOffers({
      epoch: 1n,
      selectionKey: 'k4',
      shape: singleShape(PORTABLE_MAX_BYTES + 1024n),
      capabilities: { indexedDb: true, directoryPicker: 'unavailable', opfs: true, portable: true, availableStorageBytes: 1024n },
    })
    expect(result).toMatchObject({ kind: 'unavailable', reason: 'storage-full' })
  })

  it('prefers FSA direct folder then OPFS ZIP for multi-item trees', () => {
    const shape: SelectionShape = {
      kind: 'tree',
      suggestedName: 'Album',
      rootPath: ['Album'],
      knownFileCount: 3,
      knownDirectoryCount: 0,
      knownPathBytes: 42,
      knownBytes: 10_000n,
      complete: true,
    }
    const withFsa = planArtifactOffers({
      epoch: 1n,
      selectionKey: 'k5',
      shape,
      capabilities: { indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: 1_000_000n },
    })
    expect(withFsa.kind).toBe('ready')
    if (withFsa.kind === 'ready') {
      expect(withFsa.primary.backend).toBe('fsa')
      expect(withFsa.primary.resumeSupport).toBe('pause')
      expect(withFsa.primary.artifactKind).toBe('directory-tree')
      expect(withFsa.primary.artifact.rootPath).toEqual(['Album'])
      expect(withFsa.alternatives).toMatchObject([
        { choiceId: 'opfs:zip', resumeSupport: 'continuous', suggestedName: 'Album.zip', artifact: { rootPath: ['Album'] } },
        { choiceId: 'portable:zip', resumeSupport: 'none' },
      ])
    }

    const unverifiedPicker = planArtifactOffers({
      epoch: 2n,
      selectionKey: 'k5',
      shape,
      capabilities: {
        indexedDb: true, directoryPicker: 'unverified', opfs: true, portable: true, availableStorageBytes: 1_000_000n,
      },
    })
    expect(unverifiedPicker).toMatchObject({
      kind: 'ready',
      primary: { choiceId: 'opfs:zip', recommended: true },
      alternatives: [
        { choiceId: 'portable:zip', recommended: false },
        { choiceId: 'fsa:tree', recommended: false },
      ],
    })
  })

  it('estimates peak space only for complete trees and admits OPFS on the cost of one ZIP', () => {
    const shape = {
      kind: 'tree' as const, suggestedName: 'Photos', rootPath: [],
      knownFileCount: 2, knownDirectoryCount: 0, knownPathBytes: 10, knownBytes: 1024n,
    }
    const writer = new StreamingZipWriter({ maxBytes: PORTABLE_MAX_BYTES })
    for (const name of ['a.jpg', 'b.jpg']) writer.beginFile([name], 0n).close()
    const zipBytes = BigInt(writer.finalize().size) + shape.knownBytes
    const plan = (complete: boolean, opfs: boolean) => planArtifactOffers({
      epoch: 1n, selectionKey: 'photos', shape: { ...shape, complete },
      capabilities: { indexedDb: true, directoryPicker: 'unverified', opfs, portable: true, availableStorageBytes: zipBytes },
    })
    expect(plan(true, true)).toMatchObject({
      primary: { choiceId: 'opfs:zip', archive: { kind: 'tree', peakDiskBytes: zipBytes + zipBytes + shape.knownBytes } },
      alternatives: [
        { choiceId: 'portable:zip', archive: { kind: 'tree', peakDiskBytes: zipBytes + shape.knownBytes } },
        { choiceId: 'fsa:tree' },
      ],
    })
    expect(plan(false, true)).toMatchObject({
      primary: { choiceId: 'opfs:zip', estimatedBytes: zipBytes, archive: { peakDiskBytes: null } },
    })
    expect(plan(false, false)).toMatchObject({
      primary: { choiceId: 'fsa:tree' },
      alternatives: [{ choiceId: 'portable:zip', archive: { peakDiskBytes: null } }],
    })
  })

  it('probes directoryPicker across unavailable, unverified, and available hosts', async () => {
    const webViewUa = 'Mozilla/5.0 (Linux; Android 10; K; wv) Version/4.0 Chrome/150.0 Mobile Safari/537.36'
    const viaUa = 'Mozilla/5.0 (Linux; Android 10; K) Chrome/150.0 Mobile Safari/537.36 Via/7.0'
    const androidChromeUa = 'Mozilla/5.0 (Linux; Android 10; K) Chrome/150.0 Mobile Safari/537.36'
    const desktopUa = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/150.0.0.0 Safari/537.36'
    const showDirectoryPicker = async () => ({ kind: 'directory' }) as FileSystemDirectoryHandle
    const baseWindow = {
      ...createMockDownloadWindow().windowPort,
      indexedDB: { open: () => undefined } as unknown as IDBFactory,
      navigator: { userAgent: webViewUa },
    }
    const withoutPicker = await probeBrowserOutputCapabilities(baseWindow)
    expect(withoutPicker.directoryPicker).toBe('unavailable')

    const withoutIndexedDb = await probeBrowserOutputCapabilities({
      ...createMockDownloadWindow().windowPort,
      navigator: { userAgent: desktopUa },
      showDirectoryPicker,
    })
    expect(withoutIndexedDb.directoryPicker).toBe('unavailable')

    const webViewWithPicker = await probeBrowserOutputCapabilities({
      ...baseWindow,
      showDirectoryPicker,
    })
    expect(webViewWithPicker.directoryPicker).toBe('unverified')

    const viaWithPicker = await probeBrowserOutputCapabilities({
      ...baseWindow,
      navigator: { userAgent: viaUa },
      showDirectoryPicker,
    })
    expect(viaWithPicker.directoryPicker).toBe('unverified')

    const androidChromeWithPicker = await probeBrowserOutputCapabilities({
      ...baseWindow,
      navigator: { userAgent: androidChromeUa },
      showDirectoryPicker,
    })
    expect(androidChromeWithPicker.directoryPicker).toBe('available')

    // Via can claim the same UA as Chrome while its client hints identify the actual WebView.
    for (const [brand, expected] of [['Android WebView', 'unverified'], ['Google Chrome', 'available']] as const) {
      const caps = await probeBrowserOutputCapabilities({
        ...baseWindow,
        navigator: {
          userAgent: androidChromeUa,
          userAgentData: { brands: [{ brand: 'Chromium' }, { brand }] },
        },
        showDirectoryPicker,
      })
      expect(caps.directoryPicker).toBe(expected)
    }

    const desktopWithPicker = await probeBrowserOutputCapabilities({
      ...baseWindow,
      navigator: { userAgent: desktopUa },
      showDirectoryPicker,
    })
    expect(desktopWithPicker.directoryPicker).toBe('available')
  })

  it('budgets UTF-8 paths and ZIP framing at the exact archive boundary without penalizing raw files', async () => {
    const names = ['截图.png', 'notes.txt']
    const { descriptor, catalog } = makeShareFixture(names.map((name, i) => ({ name, seed: i + 10, bytes: new Uint8Array() })))
    const shape = await inspectSelectionShape(descriptor, catalog, new SelectionPolicy(true).snapshot(), new AbortController().signal)
    assert(shape.kind === 'tree' && shape.complete)
    // Measure the writer's framing without allocating a 64 MiB payload.
    const writer = new StreamingZipWriter({ maxBytes: PORTABLE_MAX_BYTES })
    for (const name of names) writer.beginFile([name], 0n).close()
    const payload = PORTABLE_MAX_BYTES - BigInt(writer.finalize().size)
    const portableOnly = { indexedDb: false, directoryPicker: 'unavailable' as const, opfs: false, portable: true, availableStorageBytes: null }
    const plan = (selection: SelectionShape) => planArtifactOffers({
      epoch: 1n, selectionKey: 'boundary', shape: selection, capabilities: portableOnly,
    })
    expect(plan({ ...shape, knownBytes: payload })).toMatchObject({
      kind: 'ready', primary: { choiceId: 'portable:zip', estimatedBytes: PORTABLE_MAX_BYTES },
    })
    expect(plan({ ...shape, knownBytes: payload + 1n })).toMatchObject({
      kind: 'unavailable', reason: 'portable-limit-exceeded',
    })
    expect(plan(singleShape(PORTABLE_MAX_BYTES))).toMatchObject({
      kind: 'ready', primary: { choiceId: 'portable:file', estimatedBytes: PORTABLE_MAX_BYTES },
    })
  })

  it('keeps unknown trees eligible until known entries alone exceed the archive budget', () => {
    const partialTree = (knownBytes: bigint): SelectionShape => ({
      kind: 'tree',
      suggestedName: 'Album',
      rootPath: ['Album'],
      knownFileCount: knownBytes > 0n ? 1 : 0,
      knownDirectoryCount: 1,
      knownPathBytes: knownBytes > 0n ? 16 : 5,
      knownBytes,
      complete: false,
    })
    const portableOnly = { indexedDb: false, directoryPicker: 'unavailable' as const, opfs: false, portable: true, availableStorageBytes: null }

    const plan = (knownBytes: bigint) => planArtifactOffers({
      epoch: 1n, selectionKey: 'partial', shape: partialTree(knownBytes), capabilities: portableOnly,
    })
    for (const bytes of [PORTABLE_MAX_BYTES + 1n, PORTABLE_MAX_BYTES, PORTABLE_MAX_BYTES - 1n]) {
      expect(plan(bytes)).toMatchObject({ kind: 'unavailable', reason: 'portable-limit-exceeded' })
    }
    const writer = new StreamingZipWriter({ maxBytes: PORTABLE_MAX_BYTES })
    writer.addDirectory(['Album'])
    const minimumBytes = BigInt(writer.finalize().size)
    expect(plan(0n)).toMatchObject({
      kind: 'ready', primary: { choiceId: 'portable:zip', estimatedBytes: minimumBytes },
    })
    expect(plan(SMALL_FILE_PORTABLE_THRESHOLD_BYTES)).toMatchObject({
      kind: 'ready', primary: { choiceId: 'portable:zip' },
    })

    const webView = (availableStorageBytes: bigint) => planArtifactOffers({
      epoch: 1n, selectionKey: 'partial', shape: partialTree(0n),
      capabilities: { indexedDb: true, directoryPicker: 'unverified', opfs: true, portable: true, availableStorageBytes },
    })
    expect(webView(minimumBytes)).toMatchObject({
      kind: 'ready', primary: { choiceId: 'opfs:zip' }, alternatives: [{ choiceId: 'fsa:tree' }],
    })
    expect(webView(minimumBytes - 1n)).toMatchObject({
      kind: 'ready', primary: { choiceId: 'fsa:tree' }, alternatives: [{ choiceId: 'portable:zip' }],
    })

    const opfsFullNoFsa = planArtifactOffers({
      epoch: 3n,
      selectionKey: 'k8',
      shape: partialTree(PORTABLE_MAX_BYTES),
      capabilities: { indexedDb: true, directoryPicker: 'unavailable', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES },
    })
    expect(opfsFullNoFsa).toMatchObject({ kind: 'unavailable', reason: 'storage-full' })

    const opfsFullWithFsa = planArtifactOffers({
      epoch: 4n,
      selectionKey: 'k9',
      shape: partialTree(PORTABLE_MAX_BYTES + 1n),
      capabilities: { indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: 1024n },
    })
    expect(opfsFullWithFsa.kind).toBe('ready')
    if (opfsFullWithFsa.kind === 'ready') {
      expect(opfsFullWithFsa.primary.backend).toBe('fsa')
      expect(opfsFullWithFsa.alternatives).toEqual([])
    }
  })
})
