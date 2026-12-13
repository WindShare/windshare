import { assert, describe, expect, it } from 'vitest'
import { loadRetainedTasks } from '../../src/application/receive/retained'
import { SelectionPolicy } from '../../src/catalog/selection'
import { byteRange } from '../../src/content/geometry'
import { RevisionEvidenceUnavailableError } from '../../src/content/revision-comparison'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { openNewFSASession, reopenFSASession } from '../../src/output/backends/fsa'
import { openNewOPFSSession, reopenOPFSSession } from '../../src/output/backends/opfs'
import type { ReceiveStore } from '../../src/output/store/database'
import { TransferJob } from '../../src/transfer/job'
import { selectionKey, selectionSpecFromPolicy, type ArtifactKind } from '../../src/transfer/selection'
import { initialReceiveState } from '../../src/transfer/state'
import { id, makeShareFixture } from '../transfer/share-fixture'
import { FakeDirectoryHandle, MemoryReceiveStore } from './fsa-fixture'
import { createMemoryOPFSEnv, createMockDownloadWindow } from './opfs-fixture'

const file = { seed: 10, name: 'report.bin', bytes: Uint8Array.of(1, 2, 3, 4) }
const selection = new SelectionPolicy(true).snapshot()

async function interruptedDownload(kind: ArtifactKind) {
  const share = makeShareFixture([file])
  const spec = selectionSpecFromPolicy(share.descriptor.shareInstanceId, share.descriptor.syntheticRootId, selection)
  const taskId = 'interrupted-download'
  const task = {
    taskId, selection: spec, selectionKey: selectionKey(spec), lifecycle: initialReceiveState(taskId),
    artifact: kind === 'original-file'
      ? { kind, name: file.name, singleFileId: encodeBase64Url(id(file.seed)) }
      : { kind, name: kind === 'directory-tree' ? 'Folder' : 'Folder.zip' },
  }
  const memory = new MemoryReceiveStore()
  const store = memory as unknown as ReceiveStore
  const { env } = createMemoryOPFSEnv()
  const { windowPort } = createMockDownloadWindow()
  const session = kind === 'directory-tree'
    ? await openNewFSASession({
        task, store, parentHandle: new FakeDirectoryHandle('Downloads', memory.events) as unknown as FileSystemDirectoryHandle,
      })
    : await openNewOPFSSession({ task, store, env, windowPort })
  const first = await new TransferJob({
    ...share, selection, output: session.transferOutput,
    broker: {
      readRange: async function* () {
        yield { offset: 0n, data: file.bytes.slice(0, 2) }
        throw new RevisionEvidenceUnavailableError()
      },
    },
  }).run()
  assert(first.status === 'paused')
  const paused = await session.settle(first)
  await session.close()
  expect(paused.lifecycle).toMatchObject({ retainedBytes: 2n, contentWarning: { completedFileCount: 0n } })
  expect(paused.sourceRevisionFailures?.count).toBe(1n)

  const reopen = () => kind === 'directory-tree'
    ? reopenFSASession({ task: paused, store, allowPermissionPrompt: false })
    : reopenOPFSSession({ task: paused, store, env, windowPort })
  return { share, store, env, windowPort, paused, reopen }
}

describe.each(['directory-tree', 'zip-archive', 'original-file'] as const)('%s resume', kind => {
  it('restores prior failures on startup rollback but keeps them out of crash recovery', async () => {
    const { store, env, windowPort, paused, reopen } = await interruptedDownload(kind)
    const cancelled = await reopen()
    await cancelled.rollbackUnactivated()
    await cancelled.close()
    expect(await store.getTask(paused.taskId)).toEqual(paused)

    const resumed = await reopen()
    await resumed.close()
    const [recovered] = await loadRetainedTasks({ store, opfsEnv: env, windowPort })
    expect(recovered?.lifecycle).toMatchObject({ kind: 'paused', reason: 'interrupted', retainedBytes: 2n })
    expect(recovered?.lifecycle.contentWarning).toBeUndefined()
    expect(recovered?.sourceRevisionFailures).toBeUndefined()
  })

  it('reuses the checkpoint without reporting the completed file for replacement', async () => {
    const { share, store, paused, reopen } = await interruptedDownload(kind)
    const resumed = await reopen()
    const result = await new TransferJob({ ...share, selection, output: resumed.transferOutput }).run()
    assert(result.status === 'completed')
    expect(share.readRanges).toEqual([byteRange(2n, 4n)])
    if (kind === 'original-file') {
      const sealed = await store.getTask(paused.taskId)
      expect(sealed?.lifecycle.kind).toBe('ready-to-save')
      expect(sealed?.sourceRevisionFailures).toBeUndefined()
    }
    // A late pause can leave a folder or ZIP eligible for individual replacement downloads.
    const settled = await resumed.settle({ ...result, status: 'paused', pauseReason: 'user' })
    await resumed.close()
    expect(settled.lifecycle.kind).toBe(kind === 'original-file' ? 'ready-to-save' : 'paused')
    expect(settled.sourceRevisionFailures).toBeUndefined()
    expect(settled.lifecycle.contentWarning).toBeUndefined()
  })
})
