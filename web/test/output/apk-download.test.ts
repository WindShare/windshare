import { BlobReader, Uint8ArrayWriter, ZipReader } from '@zip.js/zip.js'
import { assert, describe, expect, it } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import {
  planArtifactOffers,
  PORTABLE_MAX_BYTES,
  probeBrowserOutputCapabilities,
  resolveZipEntryPath,
  shortcutArchiveResolver,
  type BrowserOutputCapabilities,
} from '../../src/output/backends/contract'
import { openNewOPFSSession } from '../../src/output/backends/opfs'
import { openPortableSession } from '../../src/output/backends/portable'
import type { ReceiveStore } from '../../src/output/store/database'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import { TransferJob } from '../../src/transfer/job'
import { artifactRootPath, selectionKey, selectionSpecFromPolicy } from '../../src/transfer/selection'
import { initialReceiveState } from '../../src/transfer/state'
import { makeShareFixture } from '../transfer/share-fixture'
import { createMemoryOPFSEnv, createMockDownloadWindow, MemoryReceiveStore } from './opfs-fixture'

const MI_BROWSER = 'Mozilla/5.0 (Linux; Android 16) Mobile Safari/537.36 XiaoMi/MiuiBrowser/20.27.1010901'
const APK_NAME = '示例.v2.APK'
const PAYLOAD = new Uint8Array([0, 1, 2, 3, 4, 5, 255, 10, 11, 12])

async function browserCapabilities(userAgent: string) {
  return probeBrowserOutputCapabilities({ ...createMockDownloadWindow().windowPort, navigator: { userAgent } })
}

function offersFor(capabilities: BrowserOutputCapabilities, name = APK_NAME, exactBytes = 1024n) {
  const file = { kind: 'file' as const, id: new Uint8Array(16).fill(1), idText: 'file', name, expectedSize: exactBytes }
  const offers = planArtifactOffers({
    epoch: 1n, selectionKey: 'selection', capabilities,
    shape: { kind: 'single-file', file, sourcePath: ['private', name], exactBytes },
  })
  assert(offers.kind === 'ready')
  return offers
}

describe('Android package downloads', () => {
  it('prefers an archive only for Mi Browser APK handoff, keeping the original accessible', async () => {
    const caps = await browserCapabilities(MI_BROWSER)
    const offers = offersFor(caps)
    expect(offers.primary.artifactKind).toBe('zip-archive')
    expect(offers.primary).toMatchObject({ choiceId: 'portable:zip', suggestedName: '示例.v2.zip', recommended: true })
    expect(offers.alternatives).toMatchObject([{ choiceId: 'portable:file', suggestedName: APK_NAME, recommended: false }])
    expect(offers.primary.artifact.singleFilePath).toEqual(['private', APK_NAME])
    expect(artifactRootPath(offers.primary.artifact)).toEqual(['private'])
    expect(resolveZipEntryPath(offers.primary.artifact, [])).toBeUndefined()
    expect(resolveZipEntryPath(offers.primary.artifact, [APK_NAME])).toEqual([APK_NAME])

    const ordinary = offersFor(caps, 'report.apk.txt')
    expect(ordinary.primary.choiceId).toBe('portable:file')
    expect(ordinary.alternatives).toEqual([])

    const chrome = offersFor(await browserCapabilities('Mozilla/5.0 (Linux; Android 16; Xiaomi) Chrome/140.0 Mobile'))
    expect(chrome.primary.choiceId).toBe('portable:file')
    expect(chrome.alternatives).toMatchObject([{ choiceId: 'portable:zip', recommended: false }])
  })

  it('keeps APK shortcuts and save choices consistent when only client hints identify Mi Browser', async () => {
    const caps = await probeBrowserOutputCapabilities({
      ...createMockDownloadWindow().windowPort,
      navigator: {
        userAgent: 'Mozilla/5.0 (Linux; Android 16; Xiaomi) Chrome/140.0 Mobile',
        userAgentData: { brands: [{ brand: 'Chromium' }, { brand: 'XiaoMiBrowser' }] },
      },
    })
    const shortcut = shortcutArchiveResolver(caps)
    const { primary, alternatives } = offersFor(caps)
    expect(primary).toMatchObject({ choiceId: 'portable:zip', archive: { kind: 'single-file' } })
    expect(alternatives.map(choice => choice.choiceId)).toEqual(['portable:file'])
    expect(shortcut?.(APK_NAME, 1024n)).toEqual(primary.archive)
    expect(shortcut?.('picture.jpg', 1024n)).toBeNull()
    expect(shortcut?.(APK_NAME, PORTABLE_MAX_BYTES)).toBeNull()
  })

  it('accounts for archive overhead separately from the original when choosing a destination', async () => {
    const caps = await browserCapabilities(MI_BROWSER)
    const exactFit = offersFor(caps, APK_NAME, PORTABLE_MAX_BYTES)
    expect(exactFit.primary.choiceId).toBe('portable:file')
    expect(exactFit.alternatives).toEqual([])

    const opfs = { ...caps, indexedDb: true, opfs: true, availableStorageBytes: PORTABLE_MAX_BYTES * 2n }
    const large = offersFor(opfs, APK_NAME, PORTABLE_MAX_BYTES)
    expect(large.primary.choiceId).toBe('opfs:zip')
    expect(large.primary.estimatedBytes).toBeGreaterThan(PORTABLE_MAX_BYTES)
    const tight = offersFor({ ...opfs, availableStorageBytes: PORTABLE_MAX_BYTES }, APK_NAME, PORTABLE_MAX_BYTES)
    expect(tight.primary.choiceId).toBe('opfs:file')
    expect(tight.alternatives.map(choice => choice.choiceId)).toEqual(['portable:file'])
  })

  it('counts extraction and retained copies separately from the quota needed for one ZIP', async () => {
    const size = 24n * 1024n * 1024n
    const caps = await browserCapabilities(MI_BROWSER)
    const zipBytes = offersFor(caps, APK_NAME, size).primary.estimatedBytes
    const offers = offersFor({ ...caps, indexedDb: true, opfs: true, availableStorageBytes: zipBytes }, APK_NAME, size)
    expect(offers.primary).toMatchObject({
      choiceId: 'opfs:zip', archive: { peakDiskBytes: zipBytes + zipBytes + size },
    })
    expect(offers.alternatives).toContainEqual(expect.objectContaining({
      choiceId: 'portable:zip', archive: expect.objectContaining({ peakDiskBytes: zipBytes + size }),
    }))
  })

  it('ranks packaging independently of storage and never offers an oversized in-memory ZIP', async () => {
    const caps = { indexedDb: true, opfs: true, availableStorageBytes: PORTABLE_MAX_BYTES * 2n }
    const mi = { ...await browserCapabilities(MI_BROWSER), ...caps }
    const chrome = { ...await browserCapabilities('Chrome/140.0'), ...caps }
    const paths = (browser: BrowserOutputCapabilities, bytes: bigint) => {
      const { primary, alternatives } = offersFor(browser, APK_NAME, bytes)
      expect(primary.recommended).toBe(true)
      expect(alternatives.every(choice => !choice.recommended)).toBe(true)
      return [primary, ...alternatives].map(choice => choice.choiceId)
    }
    const medium = PORTABLE_MAX_BYTES / 2n
    expect(paths(mi, medium)).toEqual(['opfs:zip', 'portable:zip', 'opfs:file', 'portable:file'])
    expect(paths(chrome, medium)).toEqual(['opfs:file', 'portable:file', 'opfs:zip', 'portable:zip'])
    expect(paths(mi, 1n)).toEqual(['portable:zip', 'opfs:zip', 'portable:file', 'opfs:file'])
    expect(paths(mi, PORTABLE_MAX_BYTES)).toEqual(['opfs:zip', 'opfs:file', 'portable:file'])
  })

  for (const backend of ['portable', 'opfs'] as const) {
    const selected = { seed: 10, name: APK_NAME, bytes: PAYLOAD }
    async function receive(discovered = [selected]) {
      const source = makeShareFixture([selected])
      const { descriptor, catalog } = source
      const selection = new SelectionPolicy(true).snapshot()
      const spec = selectionSpecFromPolicy(descriptor.shareInstanceId, descriptor.syntheticRootId, selection)
      const key = selectionKey(spec)
      const shape = await inspectSelectionShape(descriptor, catalog, selection, new AbortController().signal)
      const capabilities = await browserCapabilities(MI_BROWSER)
      const offers = planArtifactOffers({
        epoch: 1n, selectionKey: key, shape,
        capabilities: backend === 'portable' ? capabilities : { ...capabilities, indexedDb: true, opfs: true, portable: false },
      })
      assert(offers.kind === 'ready' && offers.primary.artifactKind === 'zip-archive')
      const { artifact, estimatedBytes } = offers.primary
      const { windowPort, downloads } = createMockDownloadWindow()
      const task = { taskId: backend, selection: spec, selectionKey: key, artifact, lifecycle: initialReceiveState(backend) }
      const session = backend === 'portable'
        ? openPortableSession({ task, windowPort })
        : await openNewOPFSSession({
            task, windowPort, store: new MemoryReceiveStore() as unknown as ReceiveStore, env: createMemoryOPFSEnv().env,
          })
      try {
        const result = await new TransferJob({
          ...makeShareFixture(discovered),
          selection, output: session.transferOutput, rootPath: artifactRootPath(artifact),
        }).run()
        assert(result.status !== 'detached')
        return { record: await session.settle(result), downloads, estimatedBytes, result }
      } finally {
        await session.close()
      }
    }

    it(`hands off a real ${backend} ZIP with the original name and bytes`, async () => {
      const { downloads, estimatedBytes } = await receive()
      expect(downloads).toHaveLength(1)
      const { blob, fileName } = downloads[0]!
      expect(fileName).toBe('示例.v2.zip')
      expect(blob.type).toBe('application/zip')
      expect(BigInt(blob.size)).toBe(estimatedBytes)
      const reader = new ZipReader(new BlobReader(blob))
      try {
        const entries = await reader.getEntries()
        expect(entries.map(entry => entry.filename)).toEqual([APK_NAME])
        const entry = entries[0]!
        assert(!entry.directory)
        expect(await entry.getData(new Uint8ArrayWriter(), { checkSignature: true })).toEqual(PAYLOAD)
      } finally {
        await reader.close()
      }
    })

    it(`does not publish an empty ${backend} ZIP when the only source disappears`, async () => {
      const { downloads, record, result } = await receive([])
      expect(result.status).toBe('completed')
      expect(downloads).toHaveLength(0)
      expect(record.lifecycle.kind).toBe('failed')
    })

    it(`rejects extra members before writing a single-file ${backend} ZIP`, async () => {
      const extra = { seed: 11, name: 'extra.txt', bytes: PAYLOAD }
      const { downloads, result } = await receive([selected, extra])
      expect(result.failedFiles).toBe(1n)
      expect(downloads).toHaveLength(0)
    })
  }
})
