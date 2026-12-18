import { BlobReader, Uint8ArrayWriter, ZipReader } from '@zip.js/zip.js'
import { assert, describe, expect, it } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import {
  planArtifactOffers,
  PORTABLE_MAX_BYTES,
  probeBrowserOutputCapabilities,
  resolveZipEntryPath,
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
    expect(offers.primary).toBe(offers.zip)
    expect(offers.primary).toMatchObject({ choiceId: 'portable:zip', suggestedName: '示例.v2.zip', recommended: true })
    expect(offers.alternatives).toMatchObject([{ choiceId: 'portable:file', suggestedName: APK_NAME, recommended: false }])
    expect(offers.primary.artifact.singleFilePath).toEqual(['private', APK_NAME])
    expect(artifactRootPath(offers.primary.artifact)).toEqual(['private'])
    expect(resolveZipEntryPath(offers.primary.artifact, [])).toBeUndefined()
    expect(resolveZipEntryPath(offers.primary.artifact, [APK_NAME])).toEqual([APK_NAME])

    const ordinary = offersFor(caps, 'report.apk.txt')
    expect(ordinary.primary.choiceId).toBe('portable:file')
    expect(ordinary.zip).toBeNull()

    const chrome = offersFor(await browserCapabilities('Mozilla/5.0 (Linux; Android 16; Xiaomi) Chrome/140.0 Mobile'))
    expect(chrome.primary.choiceId).toBe('portable:file')
    expect(chrome.zip).toMatchObject({ choiceId: 'portable:zip', recommended: false })
  })

  it('accounts for archive overhead separately from the original when choosing a destination', async () => {
    const caps = await browserCapabilities(MI_BROWSER)
    const exactFit = offersFor(caps, APK_NAME, PORTABLE_MAX_BYTES)
    expect(exactFit.primary.choiceId).toBe('portable:file')
    expect(exactFit.zip).toBeNull()

    const opfs = { ...caps, indexedDb: true, opfs: true, availableStorageBytes: PORTABLE_MAX_BYTES * 2n }
    const large = offersFor(opfs, APK_NAME, PORTABLE_MAX_BYTES)
    expect(large.primary.choiceId).toBe('opfs:zip')
    expect(large.primary.estimatedBytes).toBeGreaterThan(PORTABLE_MAX_BYTES)
    const tight = offersFor({ ...opfs, availableStorageBytes: PORTABLE_MAX_BYTES }, APK_NAME, PORTABLE_MAX_BYTES)
    expect(tight.primary.choiceId).toBe('opfs:file')
    expect(tight.zip).toBeNull()
  })

  for (const backend of ['portable', 'opfs'] as const) {
    async function receive(missing: boolean) {
      const source = makeShareFixture([{ seed: 10, name: APK_NAME, bytes: PAYLOAD }])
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
          ...(missing ? makeShareFixture([]) : source),
          selection, output: session.transferOutput, rootPath: artifactRootPath(artifact),
        }).run()
        assert(result.status === 'completed')
        return { record: await session.settle(result), downloads, estimatedBytes }
      } finally {
        await session.close()
      }
    }

    it(`hands off a real ${backend} ZIP with the original name and bytes`, async () => {
      const { downloads, estimatedBytes } = await receive(false)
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
      const { downloads, record } = await receive(true)
      expect(downloads).toHaveLength(0)
      expect(record.lifecycle.kind).toBe('failed')
    })
  }
})
