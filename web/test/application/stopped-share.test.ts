import { afterEach, describe, expect, it, vi } from 'vitest'
import type { JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import { byteRange } from '../../src/content/geometry'
import type { OutputSessionHandle } from '../../src/output/backends/contract'
import { exportPartialOPFSZip, openNewOPFSSession, OPFS_TASKS_DIRECTORY } from '../../src/output/backends/opfs'
import { ReceiveStore } from '../../src/output/store/database'
import { ReceiverConnectionState } from '../../src/receiver/connection-state'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { SenderStoppedError } from '../../src/session/runtime-types'
import { initialReceiveState } from '../../src/transfer/state'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { MemoryReceiveStore, openFolderFixture } from '../output/fsa-fixture'
import { createMemoryOPFSEnv, createMockDownloadWindow } from '../output/opfs-fixture'
import { makeJobResult, waitForSnapshot } from './receive-coordinator-fixture'

const stopped = { kind: 'ended', reason: 'share-stopped' } as const
const bytes = Uint8Array.of(1, 2, 3, 4)
const paused = makeJobResult('paused', 8n)

function fixture(memory = new MemoryReceiveStore()) {
  const store = Object.assign(memory, { close: vi.fn() }) as unknown as ReceiveStore
  vi.spyOn(ReceiveStore, 'open').mockResolvedValue(store)
  const { root, env } = createMemoryOPFSEnv()
  const { windowPort } = createMockDownloadWindow()
  const joined = { descriptor: { shareInstanceId: 'share', syntheticRootId: 'root' } } as JoinedBrowserShare
  const coordinator = new ReceiveCoordinator({
    windowPort: { ...windowPort, indexedDB: { open: vi.fn() } as unknown as IDBFactory },
    opfsEnv: env, currentJoinedShare: () => joined,
  })
  const open = (taskId: string, zip = false, shareInstance = 'share') => openNewOPFSSession({
    task: {
      taskId, lifecycle: initialReceiveState(taskId), selectionKey: taskId,
      selection: { shareInstance, syntheticRoot: 'root', defaultSelected: true, rules: [] },
      artifact: zip ? { kind: 'zip-archive', name: 'archive.zip' }
        : { kind: 'original-file', name: 'file', singleFileId: 'file', singleFileSize: 8n },
    },
    store, env, windowPort,
  })
  const object = (id: string) => root.dirs.get(OPFS_TASKS_DIRECTORY)?.files.get(id + '.part')
  return { coordinator, store, env, windowPort, open, object }
}

async function write(session: OutputSessionHandle, name: string, complete = false) {
  const writer = await session.transferOutput.openFile({
    fileId: name, path: [name], sourcePath: [name], revision: 'revision', exactSize: complete ? 4n : 8n,
  }, new AbortController().signal)
  await writer.writeAt(0n, bytes)
  if (complete) await writer.commit([byteRange(0n, 4n)])
  else await writer.pause([byteRange(0n, 4n)])
}

async function pause(session: OutputSessionHandle) {
  await write(session, 'file')
  await session.settle(paused)
  await session.close()
}

describe('confirmed share stop and retained output', () => {
  afterEach(() => vi.restoreAllMocks())

  it('scopes an authenticated stop to the joined share even before inventory loads', async () => {
    const { coordinator, store, open, object } = fixture()
    await pause(await open('own'))
    await pause(await open('foreign', false, 'other'))
    const scans = vi.spyOn(store, 'listTasksByShare')
    const connection = new ReceiverConnectionState()
    let cleanup: Promise<void> | undefined
    connection.subscribe(snapshot => { cleanup = coordinator.observeConnection(snapshot) })
    connection.failed(new SenderStoppedError())
    expect(coordinator.startBlockedReason()).toBe('shareEnded')
    await cleanup
    await coordinator.observeConnection(stopped)
    expect(scans).toHaveBeenCalledExactlyOnceWith('share')
    expect(object('own')).toBeUndefined()
    expect(await store.listTaskFiles('own')).toEqual([])
    expect(object('foreign')?.bytes).toEqual(bytes)
    await coordinator.loadRetained()
    const tasks = coordinator.getSnapshot().retained.tasks
    expect(tasks.find(t => t.taskId === 'own')?.lifecycle).toMatchObject({ kind: 'failed', reason: 'share-stopped' })
    expect(tasks.find(t => t.taskId === 'foreign')?.lifecycle.kind).toBe('paused')
    await coordinator.dispose()
  })

  it('keeps progress through denials, partial stops and identity conflicts until a complete stop round', async () => {
    const { coordinator, store, open, object } = fixture()
    await pause(await open('waiting'))
    const scans = vi.spyOn(store, 'listTasksByShare')
    const connection = new ReceiverConnectionState()
    let cleanup: Promise<void> | undefined
    connection.subscribe(snapshot => { cleanup = coordinator.observeConnection(snapshot) })
    const failure = new RelayReceiverError('stopped', { relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 } })
    connection.failed(new AggregateError([failure, new Error('timeout')]))
    await cleanup
    await coordinator.observeConnection({ kind: 'unavailable', reason: 'access-denied' })
    await coordinator.observeConnection({ kind: 'ended', reason: 'share-replaced' })
    expect(scans).not.toHaveBeenCalled()
    expect(object('waiting')?.bytes).toEqual(bytes)
    const all = await new RelayRecovery(['a', 'b']).race(new AbortController().signal,
      async () => { throw failure }, async () => undefined).catch((error: unknown) => error)
    connection.failed(all)
    await cleanup
    expect(object('waiting')).toBeUndefined()
    await coordinator.dispose()
  })

  it('waits for a pausing writer without blocking siblings and rechecks a completed file after acquiring its lock', async () => {
    const { coordinator, store, open, object } = fixture()
    const pausing = await open('pausing')
    const saving = await open('saving')
    await pause(await open('idle'))
    await coordinator.loadRetained()
    const cleanup = coordinator.observeConnection(stopped)
    await waitForSnapshot(coordinator, s => s.retained.tasks.some(t => t.taskId === 'idle' && t.lifecycle.kind === 'failed'))
    expect(object('idle')).toBeUndefined()
    expect((await store.getTask('pausing'))?.lifecycle.kind).toBe('downloading')
    await pause(pausing)
    await write(saving, 'file', true)
    await saving.close()
    await cleanup
    expect(object('pausing')).toBeUndefined()
    expect(object('saving')?.bytes).toEqual(bytes)
    expect((await store.getTask('saving'))?.lifecycle.kind).toBe('ready-to-save')
    await coordinator.dispose()
  })

  it('retires abandoned ZIP checkpoints but leaves completed members exportable offline', async () => {
    const { coordinator, store, open, object, env, windowPort } = fixture()
    const session = await open('zip', true)
    await write(session, 'done', true)
    await write(session, 'unfinished')
    await session.close()
    const before = object('zip')!.bytes.length
    await coordinator.observeConnection(stopped)
    const record = (await store.getTask('zip'))!
    expect(record.lifecycle).toMatchObject({ kind: 'partial', savedFiles: 1n, reason: 'share-stopped' })
    expect(object('zip')!.bytes.length).toBeLessThan(before)
    expect((await store.listTaskFiles('zip')).map(file => file.fileId)).toEqual(['done'])
    const blob = await exportPartialOPFSZip(record, store, env, windowPort)
    expect(await blob.text()).toContain('done')
    await coordinator.dispose()
  })

  it('leaves the bytes intact if the terminal decision cannot be persisted', async () => {
    const { coordinator, store, open, object } = fixture()
    await pause(await open('unsettled'))
    vi.spyOn(store, 'putTaskAndDeleteFiles').mockRejectedValueOnce(new Error('transaction aborted'))
    await coordinator.observeConnection(stopped)
    expect((await store.getTask('unsettled'))?.lifecycle.kind).toBe('paused')
    expect(object('unsettled')?.bytes).toEqual(bytes)
    expect(await store.listTaskFiles('unsettled')).toHaveLength(1)
    await coordinator.dispose()
  })

  it('removes only verified unfinished folder entries and keeps completed and externally modified files', async () => {
    const { memory, session, root, open } = await openFolderFixture()
    const { coordinator, store } = fixture(memory)
    for (const name of ['done', 'changed', 'unfinished']) {
      const file = await open(name)
      await file.writeAt(0n, bytes)
      if (name === 'done') {
        await file.writeAt(4n, bytes)
        await file.commit([byteRange(0n, 8n)])
      } else await file.pause([byteRange(0n, 4n)])
    }
    await session.settle(paused)
    await session.close()
    const replacement = Uint8Array.of(4, 3, 2, 1)
    ;(await root.getFileHandle('changed')).overwriteExternally(replacement)
    await coordinator.observeConnection(stopped)
    expect(root.children.has('unfinished')).toBe(false)
    expect((await root.getFileHandle('done')).bytes).toHaveLength(8)
    expect((await root.getFileHandle('changed')).bytes).toEqual(replacement)
    expect((await store.getTask('task'))?.lifecycle).toMatchObject({ kind: 'partial', savedFiles: 1n })
    await coordinator.dispose()
  })

  it('leaves explicit cleanup available when directory permission would require a prompt', async () => {
    const { memory, parent, session, open, root } = await openFolderFixture()
    const { coordinator, store } = fixture(memory)
    const file = await open('file')
    await file.writeAt(0n, bytes)
    await file.pause([byteRange(0n, 4n)])
    await session.settle(paused)
    await session.close()
    vi.spyOn(parent, 'queryPermission').mockResolvedValue('prompt')
    const prompt = vi.spyOn(parent, 'requestPermission')
    await coordinator.observeConnection(stopped)
    expect(prompt).not.toHaveBeenCalled()
    expect((await root.getFileHandle('file')).bytes).toEqual(bytes)
    expect((await store.getTask('task'))?.lifecycle).toMatchObject({ kind: 'failed', cleanupPending: true })
    await coordinator.dispose()
  })
})
