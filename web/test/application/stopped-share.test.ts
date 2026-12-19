import { afterEach, describe, expect, it, vi } from 'vitest'
import { JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import { reopenRetainedTask } from '../../src/application/receive/retained'
import type { CatalogClient } from '../../src/catalog/client'
import { byteRange } from '../../src/content/geometry'
import type { OutputSessionHandle } from '../../src/output/backends/contract'
import { exportPartialOPFSZip, openNewOPFSSession, OPFS_TASKS_DIRECTORY } from '../../src/output/backends/opfs'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { ReceiveStore } from '../../src/output/store/database'
import * as progressiveZip from '../../src/output/zip/progressive-zip'
import { ReceiverConnectionState } from '../../src/receiver/connection-state'
import { AllRelaysStoppedError, StaleShareInstanceError } from '../../src/receiver/recovery-failure'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import type { ReceiverReconnectSupervisor } from '../../src/receiver/supervisor'
import { SenderStoppedError } from '../../src/session/runtime-types'
import type { RecoveryScope } from '../../src/transfer/recovery-scope'
import { initialReceiveState } from '../../src/transfer/state'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { MemoryReceiveStore, openFolderFixture } from '../output/fsa-fixture'
import { createMemoryOPFSEnv, createMockDownloadWindow } from '../output/opfs-fixture'
import { makeJobResult, waitForSnapshot } from './receive-coordinator-fixture'

const stopped = new SenderStoppedError()
const relaysStopped = new AllRelaysStoppedError([])
const a: RecoveryScope = { share: 'local', candidates: ['a'] }
const ab: RecoveryScope = { share: 'local', candidates: ['a', 'b'] }
const bytes = Uint8Array.of(1, 2, 3, 4)
const paused = makeJobResult('paused', 8n)

function fixture(memory = new MemoryReceiveStore(), current = ab) {
  const store = Object.assign(memory, { close: vi.fn() }) as unknown as ReceiveStore
  vi.spyOn(ReceiveStore, 'open').mockResolvedValue(store)
  const { root, env } = createMemoryOPFSEnv()
  const { windowPort } = createMockDownloadWindow()
  const currentJoinedShare = vi.fn<() => JoinedBrowserShare | undefined>()
  const events: OutputTraceEvent[] = []
  const coordinator = new ReceiveCoordinator({
    outputTrace: { current: event => { events.push(event) } },
    windowPort: { ...windowPort, indexedDB: { open: vi.fn() } as unknown as IDBFactory },
    opfsEnv: env, currentJoinedShare,
  })
  const connection = new ReceiverConnectionState()
  let settlement: Promise<void> | undefined
  const joined = new JoinedBrowserShare({
    descriptor: { shareInstanceId: 'share', syntheticRootId: 'root' } as JoinedBrowserShare['descriptor'],
    recoveryScope: current, publicShareId: 'public', senderKeyHash: new Uint8Array(16),
    supervisor: { connection, close: async () => connection.close() } as ReceiverReconnectSupervisor,
    catalog: { close: vi.fn() } as unknown as CatalogClient,
    onStopped: stop => { settlement = coordinator.observeStoppedShare(stop) },
  })
  const fail = (error: unknown): Promise<void> | undefined => {
    settlement = undefined
    connection.failed(error)
    return settlement
  }
  const observe = () => {
    currentJoinedShare.mockReturnValue(joined)
    return joined.subscribeConnection(state => coordinator.setForegroundConnection(state))
  }
  const detach = observe()
  const park = () => {
    detach()
    currentJoinedShare.mockReturnValue(undefined)
    coordinator.suspendForNewShare()
  }
  const open = (taskId: string, zip = false, shareInstance = 'share', original: RecoveryScope | null = ab) => openNewOPFSSession({
    task: {
      taskId, lifecycle: initialReceiveState(taskId), selectionKey: taskId,
      ...(original === null ? {} : { recoveryScope: original }),
      selection: { shareInstance, syntheticRoot: 'root', defaultSelected: true, rules: [] },
      artifact: zip ? { kind: 'zip-archive', name: 'archive.zip' }
        : { kind: 'original-file', name: 'file', singleFileId: 'file', singleFileSize: 8n },
    },
    store, env, windowPort,
  })
  const object = (id: string) => root.dirs.get(OPFS_TASKS_DIRECTORY)?.files.get(id + '.part')
  const cleanup = () => events.filter(event => event.eventName === 'cleanup').map(event => event.payload)
  return { coordinator, store, env, windowPort, open, object, joined, cleanup, fail, observe, park, currentJoinedShare }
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

async function pausedFileBackedZip() {
  const f = fixture()
  const session = await f.open('zip', true)
  await write(session, 'done', true)
  await write(session, 'unfinished')
  await session.settle(paused)
  await session.close()
  // Exercise the real zero-copy path without allocating a large archive for each handoff race.
  const prepare = progressiveZip.preparePartialZipExport
  vi.spyOn(progressiveZip, 'preparePartialZipExport').mockImplementation((source, files, options) =>
    prepare(source, files, { ...options, detachMaxBytes: 0n }))
  return f
}

describe('confirmed share stop and retained output', () => {
  afterEach(() => vi.restoreAllMocks())

  it('scopes an authenticated stop to the joined share even before inventory loads', async () => {
    const { coordinator, store, open, object, fail } = fixture()
    await pause(await open('own'))
    await pause(await open('foreign', false, 'other'))
    const scans = vi.spyOn(store, 'listTasksByShare')
    const cleanup = fail(stopped)
    expect(coordinator.startBlockedReason()).toBe('shareEnded')
    await cleanup
    await fail(stopped)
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

  it.each([
    { evidence: 'sender', error: stopped, keepWider: false },
    { evidence: 'relay', error: relaysStopped, keepWider: true },
  ])('settles a parked session on $evidence confirmation even when its replacement succeeds', async ({ error, keepWider }) => {
    const f = fixture(undefined, a)
    await pause(await f.open('own', false, 'share', a))
    await pause(await f.open('wider'))
    await pause(await f.open('other', false, 'replacement'))
    const scans = vi.spyOn(f.store, 'listTasksByShare')

    f.park()
    const settlement = f.fail(error)
    f.currentJoinedShare.mockReturnValue({
      descriptor: { shareInstanceId: 'replacement', syntheticRootId: 'root' },
    } as JoinedBrowserShare)
    await f.joined.close()
    await settlement

    expect(scans).toHaveBeenCalledExactlyOnceWith('share')
    expect(f.object('own')).toBeUndefined()
    expect(!!f.object('wider')).toBe(keepWider)
    expect(f.object('other')?.bytes).toEqual(bytes)
    expect(f.coordinator.startBlockedReason()).toBeNull()
    await f.coordinator.dispose()
  })

  it('restores admission from a parked session without replaying checkpoint cleanup', async () => {
    const f = fixture()
    await pause(await f.open('own'))
    const scans = vi.spyOn(f.store, 'listTasksByShare')
    f.park()
    await f.fail(stopped)
    expect(f.object('own')).toBeUndefined()
    expect(f.coordinator.startBlockedReason()).toBe('connectFirst')

    f.observe()
    expect(f.coordinator.startBlockedReason()).toBe('shareEnded')
    await f.coordinator.loadRetained()
    expect(scans).toHaveBeenCalledExactlyOnceWith('share')
    await f.coordinator.dispose()
  })

  it('keeps progress when closing a parked session without a confirmed stop', async () => {
    const f = fixture()
    await pause(await f.open('own'))
    f.park()
    await f.joined.close()
    await f.fail(stopped)
    expect(f.object('own')?.bytes).toEqual(bytes)
    expect(f.cleanup()).toEqual([])
    await f.coordinator.dispose()
  })

  it('keeps progress through denials, partial stops and identity conflicts until a complete stop round', async () => {
    const { coordinator, store, open, object, fail } = fixture()
    await pause(await open('waiting'))
    const scans = vi.spyOn(store, 'listTasksByShare')
    const failure = new RelayReceiverError('stopped', { relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 } })
    await fail(new AggregateError([failure, new Error('timeout')]))
    await fail(new RelayReceiverError('denied', { relayError: { code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0 } }))
    await fail(new StaleShareInstanceError('authenticated share changed'))
    expect(scans).not.toHaveBeenCalled()
    expect(object('waiting')?.bytes).toEqual(bytes)
    const all = await new RelayRecovery(['a', 'b']).race(new AbortController().signal,
      async () => { throw failure }, async () => undefined).catch((error: unknown) => error)
    await fail(all)
    expect(object('waiting')).toBeUndefined()
    await coordinator.dispose()
  })

  it('retires only covered tasks and accepts stronger sender evidence on the same joined share', async () => {
    const { coordinator, store, open, object, cleanup, fail } = fixture(undefined, a)
    await pause(await open('both', false, 'share', ab))
    await pause(await open('one', false, 'share', a))
    await pause(await open('legacy', false, 'share', null))
    await pause(await open('conflict', false, 'share', { ...a, share: 'other' }))
    await fail(relaysStopped)
    expect(coordinator.startBlockedReason()).toBe('shareEnded')
    expect(object('one')).toBeUndefined()
    const decision = (taskId: string) => cleanup().findLast(event =>
      event.task_id === taskId && event.transition === 'checkpoint_decision')
    expect(decision('both')).toMatchObject({
      share_instance_id: 'share', action: 'retain', evidence: 'all-relays-stopped',
      relay_coverage: 'incomplete', reason: 'original-relays-not-covered',
    })
    expect(decision('legacy')).toMatchObject({ relay_coverage: 'unknown', reason: 'original-scope-missing' })
    expect(decision('conflict')).toMatchObject({ relay_coverage: 'unknown', reason: 'share-mismatch' })
    expect(decision('one')).toMatchObject({ action: 'retire', relay_coverage: 'complete' })
    expect(cleanup()).toContainEqual(expect.objectContaining({ task_id: 'one', cleanup_result: 'removed' }))
    expect(JSON.stringify(cleanup())).not.toContain('local')
    for (const id of ['both', 'legacy', 'conflict']) {
      expect(object(id)?.bytes).toEqual(bytes)
      expect((await store.getTask(id))?.lifecycle.kind).toBe('paused')
    }
    await fail(stopped)
    expect(object('both')).toBeUndefined()
    expect(decision('both')).toMatchObject({ evidence: 'sender-stopped', relay_coverage: 'not_applicable' })
    expect(object('legacy')).toBeUndefined()
    expect(object('conflict')?.bytes).toEqual(bytes)
    await coordinator.dispose()
  })

  it('checks persisted scope under the task lock after a writer in another tab finishes pausing', async () => {
    const { coordinator, open, object, store, env, windowPort, joined, fail } = fixture(undefined, a)
    await pause(await open('wider', false, 'share', ab))
    const { session } = await reopenRetainedTask({ store, opfsEnv: env, windowPort }, 'wider', () => joined)
    expect(session.record?.recoveryScope).toEqual(ab)
    const cleanup = fail(relaysStopped)
    await session.settle(paused)
    await session.close()
    await cleanup
    expect(object('wider')?.bytes).toEqual(bytes)
    expect((await store.getTask('wider'))?.recoveryScope).toEqual(ab)
    await coordinator.dispose()
  })

  it('retires history before joining without borrowing the current share or blocking its transfers', async () => {
    const { coordinator, open, object, store } = fixture()
    const earlier = { ...ab, share: 'earlier' }
    await pause(await open('covered', false, 'old', { ...a, share: 'earlier' }))
    await pause(await open('other', false, 'old', { ...earlier, candidates: ['c'] }))
    await pause(await open('legacy', false, 'old', null))
    await pause(await open('current'))
    await coordinator.loadRetained()
    const scan = vi.spyOn(store, 'listTaskFiles')
    await coordinator.observeStoppedShare({ evidence: 'all-relays-stopped', scope: earlier })
    expect(scan).toHaveBeenCalledExactlyOnceWith('covered')
    expect(object('covered')).toBeUndefined()
    expect(coordinator.getSnapshot().retained.tasks.find(task => task.taskId === 'covered')?.lifecycle.kind).toBe('failed')
    expect(coordinator.startBlockedReason()).toBeNull()
    for (const id of ['other', 'legacy', 'current']) expect(object(id)?.bytes).toEqual(bytes)
    await coordinator.dispose()
  })

  it('waits for a pausing writer without blocking siblings and rechecks a completed file after acquiring its lock', async () => {
    const { coordinator, store, open, object, fail } = fixture()
    const pausing = await open('pausing')
    const saving = await open('saving')
    await pause(await open('idle'))
    await coordinator.loadRetained()
    const cleanup = fail(stopped)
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
    const { coordinator, store, open, object, env, windowPort, fail } = fixture()
    const session = await open('zip', true)
    await write(session, 'done', true)
    await write(session, 'unfinished')
    await session.close()
    const before = object('zip')!.bytes.length
    await fail(stopped)
    const record = (await store.getTask('zip'))!
    expect(record.lifecycle).toMatchObject({ kind: 'partial', savedFiles: 1n, reason: 'share-stopped' })
    expect(object('zip')!.bytes.length).toBeLessThan(before)
    expect((await store.listTaskFiles('zip')).map(file => file.fileId)).toEqual(['done'])
    const blob = await exportPartialOPFSZip(record.taskId, { store, env, windowPort })
    expect(await blob.text()).toContain('done')
    await coordinator.dispose()
  })

  it('reclaims the tail of a paused large ZIP that never handed its file to the browser', async () => {
    const { coordinator, store, open, object, cleanup } = fixture()
    const taskId = 'unexported'
    const session = await open(taskId, true)
    const size = 17n * 1024n * 1024n
    const writer = await session.transferOutput.openFile({
      fileId: 'done', path: ['done'], sourcePath: ['done'], revision: 'revision', exactSize: size,
    }, new AbortController().signal)
    await writer.writeAt(0n, new Uint8Array(Number(size)))
    await writer.commit([byteRange(0n, size)])
    const keep = object(taskId)!.bytes.length
    await write(session, 'unfinished')
    await session.settle(paused)
    await session.close()
    expect(object(taskId)!.bytes.length).toBeGreaterThan(keep)

    await coordinator.observeStoppedShare({ evidence: 'all-relays-stopped', scope: ab })
    expect(object(taskId)!.bytes).toHaveLength(keep)
    expect((await store.getTask(taskId))?.target).toMatchObject({ allocatedLength: BigInt(keep) })
    expect((await store.listTaskFiles(taskId)).map(file => file.fileId)).toEqual(['done'])
    expect(cleanup()).toContainEqual(expect.objectContaining({ task_id: taskId, transition: 'tail_truncated' }))
    await coordinator.dispose()
  })

  it('preserves a file-backed export across a resume and a subsequent confirmed stop', async () => {
    const f = await pausedFileBackedZip()
    const before = f.object('zip')!.bytes
    const persist = vi.spyOn(f.store, 'putTask')
    const handoff = vi.spyOn(f.windowPort.URL!, 'createObjectURL')
    await exportPartialOPFSZip('zip', f)
    await exportPartialOPFSZip('zip', f)
    expect(persist).toHaveBeenCalledTimes(1)
    expect(persist).toHaveBeenCalledBefore(handoff)
    const { session } = await reopenRetainedTask({ ...f, opfsEnv: f.env }, 'zip', () => f.joined)
    await session.settle(paused)
    await session.close()
    await f.coordinator.observeStoppedShare({ evidence: 'all-relays-stopped', scope: ab })
    expect(f.object('zip')!.bytes).toBe(before)
    expect((await f.store.listTaskFiles('zip')).map(file => file.fileId)).toEqual(['done'])
    expect(f.cleanup()).toContainEqual(expect.objectContaining({ task_id: 'zip', reason: 'preserve_zip_export' }))
    await f.coordinator.dispose()
  })

  it('cannot truncate a previously shared ZIP when a resumed writer receives the stop', async () => {
    const f = await pausedFileBackedZip()
    await exportPartialOPFSZip('zip', f)
    const before = f.object('zip')!.bytes
    const { session } = await reopenRetainedTask({ ...f, opfsEnv: f.env }, 'zip', () => f.joined)
    await session.settle({ ...paused, status: 'failed', interruptedOutput: { action: 'retire', reason: 'sender-stopped' } })
    await session.close()
    expect(f.object('zip')!.bytes).toBe(before)
    expect((await f.store.getTask('zip'))?.lifecycle.kind).toBe('partial')
    await f.coordinator.dispose()
  })

  it('keeps the tail reclaimable if a file-backed handoff fails before reaching the browser', async () => {
    const f = await pausedFileBackedZip()
    const before = f.object('zip')!.bytes.length
    const handoff = vi.spyOn(f.windowPort.URL!, 'createObjectURL')
    vi.spyOn(f.store, 'putTask').mockRejectedValueOnce(new Error('transaction aborted'))
    await expect(exportPartialOPFSZip('zip', f)).rejects.toThrow('transaction aborted')
    expect(handoff).not.toHaveBeenCalled()
    handoff.mockImplementationOnce(() => { throw new Error('handoff failed') })
    await expect(exportPartialOPFSZip('zip', f)).rejects.toThrow('handoff failed')
    await f.fail(stopped)
    expect(f.object('zip')!.bytes.length).toBeLessThan(before)
    await f.coordinator.dispose()
  })

  it('leaves the bytes intact if the terminal decision cannot be persisted', async () => {
    const { coordinator, store, open, object, fail } = fixture()
    await pause(await open('unsettled'))
    vi.spyOn(store, 'putTaskAndDeleteFiles').mockRejectedValueOnce(new Error('transaction aborted'))
    await fail(stopped)
    expect((await store.getTask('unsettled'))?.lifecycle.kind).toBe('paused')
    expect(object('unsettled')?.bytes).toEqual(bytes)
    expect(await store.listTaskFiles('unsettled')).toHaveLength(1)
    await coordinator.dispose()
  })

  it('removes only verified unfinished folder entries and keeps completed and externally modified files', async () => {
    const { memory, session, root, open } = await openFolderFixture(ab)
    const { coordinator, store, fail } = fixture(memory, a)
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
    await fail(relaysStopped)
    expect((await store.getTask('task'))?.recoveryScope).toEqual(ab)
    expect((await root.getFileHandle('unfinished')).bytes).toEqual(bytes)
    await fail(stopped)
    expect(root.children.has('unfinished')).toBe(false)
    expect((await root.getFileHandle('done')).bytes).toHaveLength(8)
    expect((await root.getFileHandle('changed')).bytes).toEqual(replacement)
    expect((await store.getTask('task'))?.lifecycle).toMatchObject({ kind: 'partial', savedFiles: 1n })
    await coordinator.dispose()
  })

  it('leaves explicit cleanup available when directory permission would require a prompt', async () => {
    const { memory, parent, session, open, root } = await openFolderFixture()
    const { coordinator, store, cleanup, fail } = fixture(memory)
    const file = await open('file')
    await file.writeAt(0n, bytes)
    await file.pause([byteRange(0n, 4n)])
    await session.settle(paused)
    await session.close()
    vi.spyOn(parent, 'queryPermission').mockResolvedValue('prompt')
    const prompt = vi.spyOn(parent, 'requestPermission')
    await fail(stopped)
    expect(prompt).not.toHaveBeenCalled()
    expect(cleanup()).toContainEqual(expect.objectContaining({ task_id: 'task', transition: 'permission_denied' }))
    expect((await root.getFileHandle('file')).bytes).toEqual(bytes)
    expect((await store.getTask('task'))?.lifecycle).toMatchObject({ kind: 'failed', cleanupPending: true })
    await coordinator.dispose()
  })
})
