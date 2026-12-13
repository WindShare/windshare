import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { actionsForState, canForgetState } from '../../src/application/receive/admission'
import { byteRange } from '../../src/content/geometry'
import { discardFSATask, openNewFSASession, reopenFSASession } from '../../src/output/backends/fsa'
import type { OutputSessionHandle } from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import type { ReceiveStore } from '../../src/output/store/database'
import { RetryableFilePublishError } from '../../src/transfer/fault'
import type { SettledTransferJobResult } from '../../src/transfer/job'
import { initialReceiveState } from '../../src/transfer/state'
import { FakeDirectoryHandle, MemoryReceiveStore, openFolderFixture } from './fsa-fixture'

const paused = {
  status: 'paused', completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 8n,
  discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
} satisfies SettledTransferJobResult

const request = { fileId: 'large', path: ['large'], sourcePath: ['large'], revision: 'revision', exactSize: 8n }
const signal = new AbortController().signal
const prefix = [byteRange(0n, 2n)]
const extended = [byteRange(0n, 4n)]

async function reopen(session: OutputSessionHandle, store: ReceiveStore) {
  const task = await session.settle(paused)
  await session.close()
  return reopenFSASession({ task, store, allowPermissionPrompt: false })
}

describe('FSA publication and recovery', () => {
  it.each([
    { prior: false, persistent: false }, { prior: false, persistent: true },
    { prior: true, persistent: false }, { prior: true, persistent: true },
  ])('reconciles a rejected file record ($prior prior checkpoint, $persistent persistent error)', async ({ prior, persistent }) => {
    const { open, root, session, memory } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    if (prior) {
      await file.checkpoint(prefix, 'disconnect')
      await file.writeAt(2n, Uint8Array.of(3, 4))
    }
    const ranges = prior ? extended : prefix
    const bytes = prior ? [1, 2, 3, 4] : [1, 2]
    const put = memory.putFile.bind(memory)
    let failures = 0
    vi.spyOn(memory, 'putFile').mockImplementation(async row => {
      if (!row.fsaPendingPublish && (persistent || failures++ === 0)) throw new DOMException('quota', 'QuotaExceededError')
      await put(row)
    })
    await expect(file.checkpoint(ranges, 'disconnect')).rejects.toMatchObject({
      message: expect.stringContaining('Downloads/Folder/large'), fault: { code: 'quota-exceeded' },
    })
    expect(await memory.getFile(session.taskId, 'large')).toMatchObject({
      completedRanges: [], fsaPendingPublish: { ranges: prior ? [[0n, 2n]] : [] },
    })
    await file.abort()
    if (!persistent) {
      expect([...(await root.getFileHandle('large')).bytes]).toEqual(bytes)
      expect(await memory.getFile(session.taskId, 'large')).toMatchObject({
        completedRanges: [[0n, BigInt(bytes.length)]], fsaDiskFingerprint: { size: bytes.length },
      })
      expect((await memory.getFile(session.taskId, 'large'))?.fsaPendingPublish).toBeUndefined()
    } else if (prior) {
      expect([...(await root.getFileHandle('large')).bytes]).toEqual(bytes)
      expect(await memory.getFile(session.taskId, 'large')).toMatchObject({
        completedRanges: [], fsaPendingPublish: { ranges: [[0n, 2n]] },
      })
    } else {
      expect(root.children.has('large')).toBe(false)
      expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
    }
    await session.close()
  })

  it.each([false, true])('preserves a fully written resumed file through a metadata failure (persistent=%s)', async persistent => {
    const { open, root, session, memory } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.checkpoint(prefix, 'disconnect')
    await file.writeAt(2n, Uint8Array.of(3, 4, 5, 6, 7, 8))
    const put = memory.putFile.bind(memory)
    let attempted = false
    vi.spyOn(memory, 'putFile').mockImplementation(async row => {
      if (row.status === 'completed' && (persistent || !attempted)) {
        attempted = true
        throw new Error('write failed')
      }
      await put(row)
    })
    await expect(file.commit([byteRange(0n, 8n)])).rejects.toThrow('Downloads/Folder/large')
    await file.abort()
    const record = await memory.getFile(session.taskId, 'large')
    expect([...(await root.getFileHandle('large')).bytes]).toEqual([1, 2, 3, 4, 5, 6, 7, 8])
    if (persistent) {
      expect(record).toMatchObject({ status: 'receiving', completedRanges: [], fsaPendingPublish: { ranges: [[0n, 2n]] } })
    } else {
      expect(record).toMatchObject({ status: 'completed', completedRanges: [[0n, 8n]] })
    }
    await session.close()
  })

  it('retains a same-size replacement across the publication gap and restarts after the user moves it', async () => {
    const { open, root, session, memory, store } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.checkpoint(prefix, 'disconnect')
    await file.writeAt(2n, Uint8Array.of(3, 4))
    const put = memory.putFile.bind(memory)
    const rejected = vi.spyOn(memory, 'putFile').mockImplementation(async row => {
      if (!row.fsaPendingPublish) throw new Error('record failed')
      await put(row)
    })
    await expect(file.checkpoint(extended, 'disconnect')).rejects.toThrow('Downloads/Folder/large')
    const replacement = root.putUserFile('large', Uint8Array.of(9, 8, 7, 6))
    await file.abort()
    rejected.mockRestore()
    const resumed = await reopen(session, store)
    await expect(resumed.transferOutput.openFile(request, signal)).rejects.toMatchObject({
      fault: { code: 'target-collision' }, message: expect.stringContaining('move it aside'),
    })
    expect([...replacement.bytes]).toEqual([9, 8, 7, 6])
    expect(replacement.writableCalls).toEqual([])
    expect((await memory.getFile(session.taskId, 'large'))?.completedRanges).toEqual([])
    root.children.delete('large')
    const restarted = await resumed.transferOutput.openFile(request, signal)
    expect(restarted.completedRanges).toEqual([])
    await restarted.writeAt(0n, Uint8Array.of(5, 6))
    await restarted.pause(prefix)
    expect([...(await root.getFileHandle('large')).bytes]).toEqual([5, 6])
    expect((await memory.getFile(session.taskId, 'large'))?.completedRanges).toEqual([[0n, 2n]])
    await resumed.close()
  })

  it('recovers only the fingerprinted prior version after an interrupted close', async () => {
    const { open, root, session, store, memory } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.checkpoint(prefix, 'disconnect')
    const handle = await root.getFileHandle('large')
    const create = handle.createWritable.bind(handle)
    vi.spyOn(handle, 'createWritable').mockImplementationOnce(async options => ({
      ...await create(options), close: async () => { throw new Error('interrupted close') },
    }))
    await file.writeAt(2n, Uint8Array.of(3, 4))
    await expect(file.checkpoint(extended, 'disconnect')).rejects.toThrow('interrupted close')
    // Closing without the writer's abort callback leaves only IndexedDB and disk evidence for the next session.
    const resumed = await reopen(session, store)
    const recovered = await resumed.transferOutput.openFile(request, signal)
    expect(recovered.completedRanges).toEqual(prefix)
    expect([...handle.bytes]).toEqual([1, 2])
    expect(await memory.getFile(session.taskId, 'large')).toMatchObject({ completedRanges: [[0n, 2n]] })
    expect((await memory.getFile(session.taskId, 'large'))?.fsaPendingPublish).toBeUndefined()
    await resumed.close()
  })

  it('checks creation and publication once each, writing one row and reading it only on rediscovery', async () => {
    const { open, root, session, memory } = await openFolderFixture()
    const lookup = vi.spyOn(memory, 'getFile')
    const persist = vi.spyOn(memory, 'putFile')
    const file = await open('large')
    const ranges = [byteRange(0n, 8n)]
    await file.writeAt(0n, new Uint8Array(8))
    await file.commit(ranges)
    const handle = await root.getFileHandle('large')
    expect(lookup).not.toHaveBeenCalled()
    expect(persist).toHaveBeenCalledOnce()
    expect(handle.getFileCalls).toBe(2)
    const again = await open('large')
    expect(again.completedRanges).toEqual(ranges)
    expect(lookup).toHaveBeenCalledExactlyOnceWith(session.taskId, 'large')
    expect(handle.writableCalls).toEqual([false])
    await session.close()
  })

  it('preserves a complete file whose ordinary commit lost its only IndexedDB write', async () => {
    const { open, root, session, store, memory } = await openFolderFixture()
    const file = await open('large')
    const bytes = Uint8Array.of(1, 2, 3, 4, 5, 6, 7, 8)
    await file.writeAt(0n, bytes)
    vi.spyOn(memory, 'putFile').mockRejectedValueOnce(new Error('metadata lost'))
    await expect(file.commit([byteRange(0n, 8n)])).rejects.toThrow('Downloads/Folder/large')
    await file.abort()
    expect(await store.getFile(session.taskId, 'large')).toBeUndefined()
    const resumed = await reopen(session, store)
    await expect(resumed.transferOutput.openFile(request, signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    const physical = await root.getFileHandle('large')
    expect(physical.bytes).toEqual(bytes)
    expect(physical.writableCalls).toEqual([false])
    await resumed.close()
  })

  it.each(['pause', 'commit'] as const)('rechecks a cut before %s without opening a second stream', async action => {
    const { open, root, session, memory } = await openFolderFixture()
    const file = await open('large')
    const bytes = new Uint8Array(8).fill(4)
    const ranges = [byteRange(0n, 8n)]
    await file.writeAt(0n, bytes)
    await file.checkpoint(ranges, 'disconnect')
    const put = vi.spyOn(memory, 'putFile')
    await file[action](ranges)
    expect(put).toHaveBeenCalledTimes(action === 'pause' ? 0 : 1)
    expect((await root.getFileHandle('large')).writableCalls).toEqual([false])
    expect(await memory.getFile(session.taskId, 'large')).toMatchObject({
      status: action === 'pause' ? 'receiving' : 'completed', completedRanges: [[0n, 8n]],
    })
    await session.close()
  })

  it('verifies the named entry again when a handle outlives a same-name replacement', async () => {
    const { open, root, session } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.checkpoint(prefix, 'disconnect')
    const swapped = root.putUserFile('large', Uint8Array.of(5, 9))
    await expect(file.writeAt(2n, Uint8Array.of(3))).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect([...swapped.bytes]).toEqual([5, 9])
    expect(swapped.writableCalls).toEqual([])
    await session.close()
  })

  it('honors cancellation during a slow prefix copy and leaves the verified checkpoint usable', async () => {
    const { session, root, memory } = await openFolderFixture()
    const controller = new AbortController()
    const file = await session.transferOutput.openFile(request, controller.signal)
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.checkpoint(prefix, 'disconnect')
    const physical = await root.getFileHandle('large')
    const create = physical.createWritable.bind(physical)
    const write = vi.fn(), abort = vi.fn()
    const cancelled = new DOMException('user pause', 'AbortError')
    vi.spyOn(physical, 'createWritable').mockImplementationOnce(async options => {
      const stream = await create(options)
      controller.abort(cancelled)
      return { ...stream, write, abort: async () => { abort() } }
    })
    await expect(file.writeAt(2n, Uint8Array.of(9))).rejects.toBe(cancelled)
    expect(write).not.toHaveBeenCalled()
    expect(abort).toHaveBeenCalledOnce()
    await file.pause(prefix)
    expect([...physical.bytes]).toEqual([1, 2])
    expect((await memory.getFile(session.taskId, 'large'))?.completedRanges).toEqual([[0n, 2n]])
    await session.close()
  })

  it.each(['directory', 'single-file'] as const)('reclaims an uncommitted 0-byte %s placeholder after an abrupt exit during first write', async mode => {
    const memory = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', memory.events)
    const store = memory as unknown as ReceiveStore
    const artifact = mode === 'single-file'
      ? { kind: 'directory-tree' as const, name: 'large', singleFileId: 'large' }
      : { kind: 'directory-tree' as const, name: 'Folder' }
    const session = await openNewFSASession({
      task: {
        taskId: `crash-${mode}`, selectionKey: 'selection',
        selection: { shareInstance: 'share', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        artifact, lifecycle: initialReceiveState(`crash-${mode}`),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle, store,
    })
    const writer = await session.transferOutput.openFile(request, signal)
    await writer.writeAt(0n, Uint8Array.of(1, 2, 3, 4))
    // Simulate closing the page before commit or pause: no file row is persisted and disk stays 0 bytes.
    await session.close()
    const container = mode === 'single-file' ? parent : await parent.getDirectoryHandle('Folder')
    expect([...(await container.getFileHandle('large')).bytes]).toEqual([])
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()

    const traces: OutputTraceEvent[] = []
    const persisted = (await memory.getTask(session.taskId))!
    const reopened = await reopenFSASession({
      task: persisted, store, allowPermissionPrompt: false,
      diagnostics: { backend: 'file_system_access', trace: { current: event => traces.push(event) } },
    })
    // Concurrent opens colliding onto the same reclaimed placeholder handle must admit only one owner.
    const [firstOutcome, secondOutcome] = await Promise.allSettled([
      reopened.transferOutput.openFile(request, signal),
      reopened.transferOutput.openFile({ ...request, fileId: 'other' }, signal),
    ])
    expect(firstOutcome.status).toBe('fulfilled')
    expect(secondOutcome).toMatchObject({ status: 'rejected', reason: { fault: { code: 'target-collision' } } })
    if (firstOutcome.status !== 'fulfilled') throw new Error('expected first open to reclaim placeholder')
    const resumed = firstOutcome.value
    expect(resumed.completedRanges).toEqual([])
    expect(traces).toContainEqual({
      eventName: 'reopen',
      payload: { backend: 'file_system_access', task_id: session.taskId, file_id: 'large', transition: 'placeholder_reclaimed' },
    })
    const payload = Uint8Array.of(1, 2, 3, 4, 5, 6, 7, 8)
    await resumed.writeAt(0n, payload)
    await resumed.commit([byteRange(0n, 8n)])
    expect([...(await container.getFileHandle('large')).bytes]).toEqual([...payload])
    expect(await memory.getFile(session.taskId, 'large')).toMatchObject({ status: 'completed', completedRanges: [[0n, 8n]] })
    await reopened.close()
  })

  it('removes a reclaimed 0-byte placeholder cleanly when the resumed attempt aborts before publication', async () => {
    const { open, root, session, store } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    const physical = await root.getFileHandle('large')
    // Age the task and placeholder together to confirm abort uses the placeholder's original mtime, not reopen time.
    const earlier = Date.now() - 60_000
    const task = (await store.getTask(session.taskId))!
    if (task.target.kind === 'fsa' && !task.target.singleFile) {
      await store.putTask({ ...task, target: { ...task.target, reservedAtMs: earlier } })
    }
    physical.lastModified = earlier + 500
    await session.close()

    const reopened = await reopenFSASession({ task: (await store.getTask(session.taskId))!, store, allowPermissionPrompt: false })
    const resumed = await reopened.transferOutput.openFile(request, signal)
    await resumed.abort(new DOMException('stopped', 'AbortError'))
    expect(root.children.has('large')).toBe(false)
    await reopened.close()
  })

  it('preserves an empty file already present at the first lookup in a fresh session', async () => {
    const { root, session, open } = await openFolderFixture()
    onTestFinished(() => session.close())
    const existing = root.putUserFile('large', new Uint8Array(0), Date.now())
    await expect(open('large')).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(await root.getFileHandle('large')).toBe(existing)
  })

  it('allows one coarse timestamp tick before reservation but no grace period after reopen', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    onTestFinished(() => { vi.useRealTimers() })
    const { open, root, session, store } = await openFolderFixture()
    const earliestMs = Date.now() - 2_000
    await open('large')
    const placeholder = await root.getFileHandle('large')
    placeholder.lastModified = earliestMs
    const older = root.putUserFile('older', new Uint8Array(0), earliestMs - 1)

    vi.setSystemTime(Date.now() + 10_000)
    const reopened = await reopen(session, store)
    onTestFinished(() => reopened.close())
    const newer = root.putUserFile('newer', new Uint8Array(0), Date.now() + 1)
    for (const existing of [older, newer]) {
      const { name } = existing
      await expect(reopened.transferOutput.openFile({ ...request, fileId: name, path: [name] }, signal))
        .rejects.toMatchObject({ fault: { code: 'target-collision' } })
      expect(await root.getFileHandle(name)).toBe(existing)
    }
    const reclaimed = await reopened.transferOutput.openFile(request, signal)
    await reclaimed.abort()
    expect(root.children.has('large')).toBe(false)
  })
})

describe('FSA directory file creation', () => {
  const TEN_MINUTES_MS = 10 * 60 * 1_000

  async function openFolderWithDiskTime(offsetMs: number, bytes = new Uint8Array(0)) {
    vi.useFakeTimers({ toFake: ['Date'] })
    onTestFinished(() => { vi.useRealTimers() })
    const fixture = await openFolderFixture()
    onTestFinished(() => fixture.session.close())
    const { root } = fixture
    const lookup = root.getFileHandle.bind(root)
    vi.spyOn(root, 'getFileHandle').mockImplementation(async (name, options) => {
      // A create request can return a file placed there since the missing-name probe.
      if (options?.create && !root.children.has(name)) root.putUserFile(name, bytes, Date.now() + offsetMs)
      return lookup(name, options)
    })
    return fixture
  }

  it.each([5_000, TEN_MINUTES_MS, -TEN_MINUTES_MS])('publishes unchanged files with a %i ms disk offset', async offsetMs => {
    const { open, root, session, memory } = await openFolderWithDiskTime(offsetMs)
    const file = await open('large')
    await file.writeAt(0n, new Uint8Array(8).fill(7))
    await file.commit([byteRange(0n, 8n)])
    expect((await root.getFileHandle('large')).bytes).toEqual(new Uint8Array(8).fill(7))

    const empty = await session.transferOutput.openFile({ ...request, fileId: 'empty', path: ['empty'], exactSize: 0n }, signal)
    await empty.commit([])
    expect(await memory.getFile(session.taskId, 'empty')).toMatchObject({ status: 'completed', size: 0n })
  })

  it('keeps the first checkpoint resumable and removes only the cancelled placeholder when disk time is ahead', async () => {
    const { open, root, session, store } = await openFolderWithDiskTime(TEN_MINUTES_MS)
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    expect(await file.checkpoint(prefix, 'disconnect')).toBe('saved')
    const cancelled = await open('cancelled')
    await cancelled.abort()
    expect(root.children.has('cancelled')).toBe(false)

    const resumed = await reopen(session, store)
    onTestFinished(() => resumed.close())
    const restored = await resumed.transferOutput.openFile(request, signal)
    expect(restored.completedRanges).toEqual(prefix)
    expect([...(await root.getFileHandle('large')).bytes]).toEqual([1, 2])
  })

  it('preserves non-empty files that appear between the missing-name probe and creation', async () => {
    const bytes = Uint8Array.of(9)
    const { open, root, session, memory } = await openFolderWithDiskTime(0, bytes)
    await expect(open('large')).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    const physical = await root.getFileHandle('large')
    expect(physical.bytes).toEqual(bytes)
    expect(physical.writableCalls).toEqual([])
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
  })

  it('detects a 1 ms change to a clock-skewed placeholder on publish and abort', async () => {
    const { open, root, session, memory } = await openFolderWithDiskTime(-TEN_MINUTES_MS)
    const file = await open('large')
    await file.writeAt(0n, new Uint8Array(8))
    const physical = await root.getFileHandle('large')
    physical.overwriteExternally(new Uint8Array(0), physical.lastModified - 1)
    await expect(file.commit([byteRange(0n, 8n)])).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    await file.abort()
    expect(await root.getFileHandle('large')).toBe(physical)
    expect(physical.bytes).toHaveLength(0)
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
  })
})

describe('FSA placeholder verification', () => {
  const origins = ['fresh', 'reserved', 'reclaimed'] as const

  async function openPlaceholder(mode: typeof origins[number], taskId: string, exactSize: bigint) {
    const memory = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', memory.events)
    const store = memory as unknown as ReceiveStore
    const traces: OutputTraceEvent[] = []
    const diagnostics = { backend: 'file_system_access' as const, trace: { current: (event: OutputTraceEvent) => traces.push(event) } }
    const artifact = mode === 'reserved'
      ? { kind: 'directory-tree' as const, name: 'large', singleFileId: 'large' }
      : { kind: 'directory-tree' as const, name: 'Folder' }
    let session = await openNewFSASession({
      task: {
        taskId, selectionKey: 'selection',
        selection: { shareInstance: 'share', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        artifact, lifecycle: initialReceiveState(taskId),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle, store, diagnostics,
    })
    const file = { ...request, exactSize }
    if (mode === 'reclaimed') {
      await session.transferOutput.openFile(file, signal)
      await session.close()
      session = await reopenFSASession({ task: (await memory.getTask(taskId))!, store, allowPermissionPrompt: false, diagnostics })
    }
    const container = mode === 'reserved' ? parent : await parent.getDirectoryHandle('Folder')
    const writer = await session.transferOutput.openFile(file, signal)
    const physical = await container.getFileHandle('large')
    return { memory, container, session, writer, physical, traces }
  }

  it.each([
    { mode: 'fresh', edit: 'before-write' },
    { mode: 'fresh', edit: 'before-close' },
    { mode: 'reserved', edit: 'before-write' },
    { mode: 'reserved', edit: 'before-close' },
    { mode: 'reclaimed', edit: 'before-write' },
    { mode: 'reclaimed', edit: 'before-close' },
  ] as const)(
    'preserves a $mode placeholder edited externally ($edit)',
    async ({ mode, edit }) => {
      const taskId = `toctou-write-${mode}-${edit}`
      const { session, memory, writer, physical, container, traces } = await openPlaceholder(mode, taskId, request.exactSize)
      const write = () => writer.writeAt(0n, new Uint8Array(8))
      if (edit === 'before-close') await write()
      // A coarse filesystem clock can give the user edit the same timestamp as the reservation.
      physical.overwriteExternally(Uint8Array.of(9, 8, 7), physical.lastModified)

      const conflict = { fault: { code: 'target-collision' } }
      if (edit === 'before-write' && mode !== 'fresh') {
        await expect(write()).rejects.toMatchObject(conflict)
        expect(physical.writableCalls).toHaveLength(0)
      } else {
        if (edit === 'before-write') await write()
        await expect(writer.commit([byteRange(0n, 8n)])).rejects.toMatchObject(conflict)
      }
      expect(memory.events).not.toContain('writer.close:large')
      expect(traces).toContainEqual({
        eventName: 'output_write',
        payload: {
          backend: 'file_system_access', task_id: taskId, file_id: 'large',
          transition: 'placeholder_conflict',
          placeholder_kind: `${mode}-placeholder`,
        },
      })
      await writer.abort(new DOMException('conflict', 'AbortError'))
      expect([...(await container.getFileHandle('large')).bytes]).toEqual([9, 8, 7])
      expect(await memory.getFile(taskId, 'large')).toBeUndefined()
      await session.close()
    },
  )

  it.each(origins)('verifies a %s placeholder before committing a remote 0-byte file', async mode => {
    const conflicted = await openPlaceholder(mode, `empty-conflict-${mode}`, 0n)
    conflicted.physical.overwriteExternally(Uint8Array.of(4, 2))
    await expect(conflicted.writer.commit([])).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    await conflicted.writer.abort()
    expect([...(await conflicted.container.getFileHandle('large')).bytes]).toEqual([4, 2])
    expect(await conflicted.memory.getFile(conflicted.session.taskId, 'large')).toBeUndefined()
    await conflicted.session.close()

    const clean = await openPlaceholder(mode, `empty-clean-${mode}`, 0n)
    await clean.writer.commit([])
    expect(await clean.memory.getFile(clean.session.taskId, 'large')).toMatchObject({
      status: 'completed', size: 0n, completedRanges: [],
    })
    await clean.session.close()
  })

  it('preserves a fresh empty file whose modification time advanced during the write', async () => {
    const { session, memory, container, physical, writer } = await openPlaceholder('fresh', 'newer-empty', 2n)
    await writer.writeAt(0n, Uint8Array.of(1, 2))
    physical.overwriteExternally(new Uint8Array(0))
    await expect(writer.commit(prefix)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    await writer.abort()
    expect(await container.getFileHandle('large')).toBe(physical)
    expect(physical.bytes).toHaveLength(0)
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
    await session.close()
  })

  it('reports lost access at publication without replacing or deleting an unreadable destination', async () => {
    const { session, memory, container, physical, writer } = await openPlaceholder('fresh', 'lost-access', 2n)
    await writer.writeAt(0n, Uint8Array.of(1, 2))
    vi.spyOn(physical, 'getFile').mockRejectedValue(new DOMException('denied', 'NotAllowedError'))
    await expect(writer.commit(prefix)).rejects.toMatchObject({ fault: { code: 'permission-denied' } })
    await writer.abort()
    expect(await container.getFileHandle('large')).toBe(physical)
    expect(physical.bytes).toHaveLength(0)
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
    await session.close()
  })

  it('preserves a reclaimed 0-byte placeholder on abort when its exact fingerprint changed', async () => {
    const { open, root, session, store } = await openFolderFixture()
    await open('large')
    const physical = await root.getFileHandle('large')
    const originalMtime = physical.lastModified
    await session.close()

    const reopened = await reopenFSASession({ task: (await store.getTask(session.taskId))!, store, allowPermissionPrompt: false })
    const resumed = await reopened.transferOutput.openFile(request, signal)
    // Simulate an external 0-byte replacement with a newer mtime before abort runs.
    physical.overwriteExternally(new Uint8Array(0), originalMtime + 1)
    await resumed.abort(new DOMException('stopped', 'AbortError'))
    expect(root.children.has('large')).toBe(true)
    await reopened.close()
  })

  it('rejects reclaiming a completed 0-byte file, an unfinished 0-byte file, or a coarse-mtime same-session 0-byte commit', async () => {
    const { root, session, store, memory } = await openFolderFixture()
    const emptyCompleted = await session.transferOutput.openFile({
      fileId: 'done-empty', path: ['a.txt'], sourcePath: ['a.txt'], revision: 'r1', exactSize: 0n,
    }, signal)
    await emptyCompleted.commit([])

    // Leave an unfinished file whose pending publish still points at its 0-byte on-disk entry.
    const unfinished = await session.transferOutput.openFile({
      fileId: 'unfinished-empty', path: ['pending.txt'], sourcePath: ['pending.txt'], revision: 'r2', exactSize: 8n,
    }, signal)
    const pendingHandle = await root.getFileHandle('pending.txt')
    const createWritable = pendingHandle.createWritable.bind(pendingHandle)
    vi.spyOn(pendingHandle, 'createWritable').mockImplementationOnce(async options => ({
      ...await createWritable(options), close: async () => { throw new Error('interrupted close') },
    }))
    await unfinished.writeAt(0n, Uint8Array.of(1, 2))
    await expect(unfinished.pause(prefix)).rejects.toThrow('interrupted close')

    // Also leave a genuine uncommitted 0-byte placeholder to verify crash recovery stays intact.
    await session.transferOutput.openFile({
      fileId: 'orphan', path: ['orphan.txt'], sourcePath: ['orphan.txt'], revision: 'r3', exactSize: 4n,
    }, signal)
    await session.close()

    const traces: OutputTraceEvent[] = []
    const persisted = (await memory.getTask(session.taskId))!
    const reopened = await reopenFSASession({
      task: persisted, store, allowPermissionPrompt: false,
      diagnostics: { backend: 'file_system_access', trace: { current: event => traces.push(event) } },
    })

    // 1. Completed 0-byte file from Run 1 cannot be adopted by another fileId.
    const doneHandle = await root.getFileHandle('a.txt')
    await expect(reopened.transferOutput.openFile({
      fileId: 'replacement', path: ['a.txt'], sourcePath: ['a.txt'], revision: 'r-new', exactSize: 8n,
    }, signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(root.children.has('a.txt')).toBe(true)
    expect(doneHandle.writableCalls).toEqual([])
    expect(await memory.getFile(session.taskId, 'replacement')).toBeUndefined()
    expect(await reopened.transferOutput.checkCompleted?.('done-empty', signal)).toEqual({ size: 0n })

    // 2. Unfinished 0-byte file from Run 1 cannot be adopted by another fileId.
    await expect(reopened.transferOutput.openFile({
      fileId: 'other-pending', path: ['pending.txt'], sourcePath: ['pending.txt'], revision: 'r-new', exactSize: 8n,
    }, signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(root.children.has('pending.txt')).toBe(true)
    expect(await memory.getFile(session.taskId, 'other-pending')).toBeUndefined()

    // 3. Same-session 0-byte commit whose coarse filesystem mtime falls <= reopenedAtMs stays protected.
    const sameSession = await reopened.transferOutput.openFile({
      fileId: 'run2-empty', path: ['b.txt'], sourcePath: ['b.txt'], revision: 'r4', exactSize: 0n,
    }, signal)
    await sameSession.commit([])
    const run2Handle = await root.getFileHandle('b.txt')
    run2Handle.lastModified = doneHandle.lastModified
    await expect(reopened.transferOutput.openFile({
      fileId: 'run2-collision', path: ['b.txt'], sourcePath: ['b.txt'], revision: 'r5', exactSize: 8n,
    }, signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(root.children.has('b.txt')).toBe(true)
    expect(await memory.getFile(session.taskId, 'run2-collision')).toBeUndefined()

    // 4. Genuine uncommitted placeholder still reclaims without scanning unrelated completed handles.
    const doneSameEntrySpy = vi.spyOn(doneHandle, 'isSameEntry')
    const reclaimed = await reopened.transferOutput.openFile({
      fileId: 'orphan', path: ['orphan.txt'], sourcePath: ['orphan.txt'], revision: 'r3', exactSize: 4n,
    }, signal)
    await reclaimed.writeAt(0n, Uint8Array.of(9, 8, 7, 6))
    await reclaimed.commit([byteRange(0n, 4n)])
    expect(doneSameEntrySpy).not.toHaveBeenCalled()
    expect([...(await root.getFileHandle('orphan.txt')).bytes]).toEqual([9, 8, 7, 6])

    expect(traces).toContainEqual({
      eventName: 'reopen',
      payload: {
        backend: 'file_system_access', task_id: session.taskId, file_id: 'replacement',
        transition: 'placeholder_owned', owner_kind: 'completed',
      },
    })
    expect(traces).toContainEqual({
      eventName: 'reopen',
      payload: {
        backend: 'file_system_access', task_id: session.taskId, file_id: 'other-pending',
        transition: 'placeholder_owned', owner_kind: 'unfinished',
      },
    })
    expect(traces).toContainEqual({
      eventName: 'reopen',
      payload: {
        backend: 'file_system_access', task_id: session.taskId, file_id: 'run2-collision',
        transition: 'placeholder_owned', owner_kind: 'completed',
      },
    })
    await reopened.close()
  })
})

describe('FSA terminal cleanup', () => {
  it('defers physical cleanup until settlement is durable and retries a partially retired inventory', async () => {
    const { session, open, root, parent, memory, store } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.pause(prefix)
    const failure = { ...paused, status: 'failed' } as const
    vi.spyOn(memory, 'putTask').mockRejectedValueOnce(new Error('terminal write failed'))
    await expect(session.settle(failure)).rejects.toThrow('terminal write failed')
    expect((await memory.getTask(session.taskId))?.lifecycle.kind).toBe('downloading')
    expect((await memory.getFile(session.taskId, 'large'))?.completedRanges).toEqual([[0n, 2n]])
    expect([...(await root.getFileHandle('large')).bytes]).toEqual([1, 2])

    vi.spyOn(memory, 'deleteFiles').mockRejectedValueOnce(new Error('retirement interrupted'))
    const record = await session.settle(failure)
    expect(record.lifecycle).toMatchObject({ kind: 'failed', cleanupPending: true })
    expect(actionsForState(record.lifecycle, 'fsa')).toEqual(['discard'])
    expect(parent.children.has('Folder')).toBe(false)
    expect(await memory.getFile(session.taskId, 'large')).toBeDefined()
    await session.close()
    await discardFSATask(record, store)
    expect(await memory.getTask(session.taskId)).toBeUndefined()
    expect(await memory.getFile(session.taskId, 'large')).toBeUndefined()
  })

  it.each(['directory', 'single-file'] as const)(
    'prompts for permission and retains reserved %s placeholder until granted when paused before the first file record',
    async mode => {
      const memory = new MemoryReceiveStore()
      const parent = new FakeDirectoryHandle('Downloads', memory.events)
      const store = memory as unknown as ReceiveStore
      const traces: OutputTraceEvent[] = []
      const name = mode === 'single-file' ? 'clip.mkv' : 'Album'
      const artifact = mode === 'single-file'
        ? { kind: 'directory-tree' as const, name, singleFileId: 'f1' }
        : { kind: 'directory-tree' as const, name }
      const session = await openNewFSASession({
        task: {
          taskId: `paused-placeholder-${mode}`,
          selectionKey: `sel-${mode}`,
          selection: { shareInstance: 's1', syntheticRoot: 'root', defaultSelected: true, rules: [] },
          artifact,
          lifecycle: initialReceiveState(`paused-placeholder-${mode}`),
        },
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store,
      })
      const record = await session.settle({
        status: 'paused', pauseReason: 'user',
        completedFiles: 0n, completedBytes: 0n, discoveredFiles: 0n, discoveredBytes: 0n,
        discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
      })
      await session.close()

      expect(await memory.listTaskFiles(record.taskId)).toEqual([])
      expect(parent.children.has(name)).toBe(true)

      const query = vi.spyOn(parent, 'queryPermission').mockResolvedValueOnce('prompt')
      const prompt = vi.spyOn(parent, 'requestPermission').mockResolvedValueOnce('denied')
      await expect(discardFSATask(record, store, undefined, {
        backend: 'file_system_access',
        trace: { current: event => traces.push(event) },
      })).rejects.toMatchObject({ fault: { code: 'permission-denied' } })

      expect(query).toHaveBeenCalledOnce()
      expect(prompt).toHaveBeenCalledOnce()
      expect(await memory.getTask(record.taskId)).toBeDefined()
      expect(parent.children.has(name)).toBe(true)
      expect(traces).toContainEqual({
        eventName: 'cleanup',
        payload: { backend: 'file_system_access', task_id: record.taskId, transition: 'permission_denied' },
      })

      // Once folder permission is granted on retry, both the reserved placeholder and task record are removed.
      await discardFSATask(record, store)
      expect(parent.children.has(name)).toBe(false)
      expect(await memory.getTask(record.taskId)).toBeUndefined()
    },
  )

  it.each(['directory', 'single-file'] as const)(
    'clears cleanupPending on cleanly settled failed %s tasks and retains retryable discard when terminal cleanup is deferred',
    async mode => {
      const memory = new MemoryReceiveStore()
      const parent = new FakeDirectoryHandle('Downloads', memory.events)
      const store = memory as unknown as ReceiveStore
      const makeTask = (taskId: string, name: string) => ({
        taskId,
        selectionKey: `sel-${taskId}`,
        selection: { shareInstance: 's1', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        artifact: mode === 'single-file'
          ? { kind: 'directory-tree' as const, name, singleFileId: `file-${taskId}` }
          : { kind: 'directory-tree' as const, name },
        lifecycle: initialReceiveState(taskId),
      })

      // 1. Cleanly settled failed task removes its placeholder during settle, switches to forget, and never prompts later.
      const cleanName = mode === 'single-file' ? 'clean.bin' : 'CleanDir'
      const cleanSession = await openNewFSASession({
        task: makeTask(`clean-fail-${mode}`, cleanName),
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store,
      })
      const cleanFailed = await cleanSession.settle({
        status: 'stopped', completedFiles: 0n, completedBytes: 0n,
        discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
      })
      await cleanSession.close()

      expect(parent.children.has(cleanName)).toBe(false)
      expect(cleanFailed.lifecycle).toMatchObject({ kind: 'failed', reason: 'cancelled' })
      expect(cleanFailed.lifecycle.kind === 'failed' ? cleanFailed.lifecycle.cleanupPending : undefined).toBeUndefined()
      expect(actionsForState(cleanFailed.lifecycle, 'fsa')).toEqual(['forget'])

      const cleanQuery = vi.spyOn(parent, 'queryPermission').mockResolvedValue('prompt')
      const cleanPrompt = vi.spyOn(parent, 'requestPermission').mockResolvedValue('denied')
      await discardFSATask(cleanFailed, store)
      expect(cleanQuery).not.toHaveBeenCalled()
      expect(cleanPrompt).not.toHaveBeenCalled()
      expect(await memory.getTask(cleanFailed.taskId)).toBeUndefined()
      cleanQuery.mockRestore()
      cleanPrompt.mockRestore()

      // 2. Failed task whose terminal placeholder cleanup fails keeps cleanupPending and retries with permission prompting.
      const deferredName = mode === 'single-file' ? 'deferred.bin' : 'DeferredDir'
      const deferredSession = await openNewFSASession({
        task: makeTask(`deferred-fail-${mode}`, deferredName),
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store,
      })
      vi.spyOn(parent, 'removeEntry').mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'))
      const deferredFailed = await deferredSession.settle({
        status: 'stopped', completedFiles: 0n, completedBytes: 0n,
        discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
      })
      await deferredSession.close()

      expect(parent.children.has(deferredName)).toBe(true)
      expect(deferredFailed.lifecycle).toMatchObject({ kind: 'failed', reason: 'cancelled', cleanupPending: true })
      expect(actionsForState(deferredFailed.lifecycle, 'fsa')).toEqual(['discard'])
      expect(canForgetState(deferredFailed.lifecycle, 'fsa')).toBe(true)

      const deferredQuery = vi.spyOn(parent, 'queryPermission').mockResolvedValueOnce('prompt')
      const deferredPrompt = vi.spyOn(parent, 'requestPermission').mockResolvedValueOnce('denied')
      await expect(discardFSATask(deferredFailed, store)).rejects.toMatchObject({ fault: { code: 'permission-denied' } })
      expect(deferredQuery).toHaveBeenCalledOnce()
      expect(deferredPrompt).toHaveBeenCalledOnce()
      expect(parent.children.has(deferredName)).toBe(true)
      expect(await memory.getTask(deferredFailed.taskId)).toBeDefined()

      await discardFSATask(deferredFailed, store)
      expect(parent.children.has(deferredName)).toBe(false)
      expect(await memory.getTask(deferredFailed.taskId)).toBeUndefined()
    },
  )

  it('keeps selected empty directories alongside a failure-settled partial result and prunes abandoned file parents', async () => {
    const { session, root, open, memory } = await openFolderFixture()
    await session.transferOutput.ensureDirectory?.({ path: ['keep'], directoryId: 'keep' }, signal)
    const complete = await open('saved')
    await complete.writeAt(0n, new Uint8Array(8))
    await complete.commit([byteRange(0n, 8n)])
    const file = await session.transferOutput.openFile({ ...request, path: ['unfinished', 'large'] }, signal)
    await file.abort()
    await session.settle({
      ...paused, status: 'partial', partialReason: 'failures', completedFiles: 1n, completedBytes: 8n, failedFiles: 1n,
    })
    expect([...root.children.keys()]).toEqual(['keep', 'saved'])
    expect((await memory.listTaskFiles(session.taskId)).map(row => row.fileId)).toEqual(['saved'])
    await session.close()
  })

  it.each(['failed', 'source-changed', 'source-busy'] as const)(
    'prunes discovery-created subdirectories and removes the empty root on zero-saved %s settlement',
    async status => {
      const { session, parent, root, memory } = await openFolderFixture()
      await session.transferOutput.ensureDirectory?.({ path: ['empty-sub'], directoryId: 'd1' }, signal)
      await session.transferOutput.ensureDirectory?.({ path: ['nested', 'deep'], directoryId: 'd2' }, signal)

      const record = await session.settle({
        ...paused,
        status,
        completedFiles: 0n,
        completedBytes: 0n,
        failedFiles: 1n,
        ...(status === 'failed' ? { error: new Error('source failed before openFile') } : {}),
      })
      await session.close()

      expect(parent.children.has('Folder')).toBe(false)
      expect(parent.stats.recursiveRemoveCalls).toBe(0)
      expect(record.lifecycle.kind).toBe('failed')
      expect(record.lifecycle.kind === 'failed' ? record.lifecycle.cleanupPending : undefined).toBeUndefined()
      expect(actionsForState(record.lifecycle, 'fsa')).toEqual(['forget'])
      expect(await memory.listTaskFiles(session.taskId)).toEqual([])

      // Foreign user files placed inside a discovery-created directory stay protected by non-recursive removal.
      const protectedFixture = await openFolderFixture()
      await protectedFixture.session.transferOutput.ensureDirectory?.({ path: ['nested', 'deep'], directoryId: 'd3' }, signal)
      const nestedDir = await protectedFixture.root.getDirectoryHandle('nested')
      const deepDir = await nestedDir.getDirectoryHandle('deep')
      deepDir.putUserFile('notes.txt', Uint8Array.of(1, 2, 3))
      await protectedFixture.session.settle({
        ...paused, status, completedFiles: 0n, completedBytes: 0n, failedFiles: 1n,
      })
      await protectedFixture.session.close()
      expect(protectedFixture.parent.children.has('Folder')).toBe(true)
      expect(deepDir.children.has('notes.txt')).toBe(true)
      expect(protectedFixture.parent.stats.recursiveRemoveCalls).toBe(0)
      expect(root.children.size).toBe(0)
    },
  )

  it('prunes unpopulated scaffolding and safe-renamed empty dirs on stop after saved files even with prior failures', async () => {
    const memory = new MemoryReceiveStore()
    const store = memory as unknown as ReceiveStore
    const parent = new FakeDirectoryHandle('Downloads', memory.events, name => name.endsWith('.cfg'))
    const session = await openNewFSASession({
      task: {
        taskId: 'stop-after-saved',
        selectionKey: 'sel-stop-after-saved',
        selection: { shareInstance: 's1', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        artifact: { kind: 'directory-tree', name: 'Album' },
        lifecycle: initialReceiveState('stop-after-saved'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store,
    })

    await session.transferOutput.ensureDirectory?.({ path: ['day1'], directoryId: 'd1' }, signal)
    await session.transferOutput.ensureDirectory?.({ path: ['day1', 'unused-child'], directoryId: 'd1b' }, signal)
    await session.transferOutput.ensureDirectory?.({ path: ['day2', 'nested'], directoryId: 'd2' }, signal)
    await session.transferOutput.ensureDirectory?.({ path: ['config.cfg'], directoryId: 'd3' }, signal)

    const saved = await session.transferOutput.openFile({
      fileId: 'f-saved', path: ['day1', 'photo.jpg'], sourcePath: ['Album', 'day1', 'photo.jpg'], revision: 'r1', exactSize: 4n,
    }, signal)
    await saved.writeAt(0n, Uint8Array.of(1, 2, 3, 4))
    await saved.commit([byteRange(0n, 4n)])

    const record = await session.settle({
      ...paused,
      status: 'partial',
      partialReason: 'stopped',
      completedFiles: 1n,
      completedBytes: 4n,
      discoveredFiles: 3n,
      discoveredBytes: 24n,
      discoveryComplete: false,
      failedFiles: 1n,
    })
    await session.close()

    const root = parent.children.get('Album') as FakeDirectoryHandle
    expect([...root.children.keys()]).toEqual(['day1'])
    const day1 = root.children.get('day1') as FakeDirectoryHandle
    expect([...day1.children.keys()]).toEqual(['photo.jpg'])
    expect(record.lifecycle).toMatchObject({ kind: 'partial', reason: 'stopped', savedFiles: 1n, failedFiles: 1n })
    expect(record.safeRenamed).toBeUndefined()
    expect(record.safeRenamedDirectories).toBeUndefined()
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
  })

  it('cancels a retained reopen before permission prompting and a discard before its first removal', async () => {
    const { session, open, parent, root, store, memory } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.pause(prefix)
    const record = await session.settle(paused)
    await session.close()
    const reopenSignal = new AbortController()
    vi.spyOn(parent, 'queryPermission').mockImplementationOnce(async () => {
      reopenSignal.abort()
      return 'prompt'
    })
    const prompt = vi.spyOn(parent, 'requestPermission')
    await expect(reopenFSASession({ task: record, store, allowPermissionPrompt: true, signal: reopenSignal.signal }))
      .rejects.toMatchObject({ name: 'AbortError' })
    expect(prompt).not.toHaveBeenCalled()
    expect((await memory.getTask(session.taskId))?.lifecycle.kind).toBe('paused')

    const discardSignal = new AbortController()
    const handle = await root.getFileHandle('large')
    const read = handle.getFile.bind(handle)
    vi.spyOn(handle, 'getFile').mockImplementationOnce(async () => {
      discardSignal.abort()
      return read()
    })
    await expect(discardFSATask(record, store, undefined, undefined, discardSignal.signal)).rejects.toMatchObject({ name: 'AbortError' })
    expect([...handle.bytes]).toEqual([1, 2])
    expect(root.children.get('large')).toBe(handle)
    expect(await memory.getFile(session.taskId, 'large')).toMatchObject({ completedRanges: [[0n, 2n]] })
  })

  it('retains explicit discard state after denied permission or I/O failure and skips a discharged task prompt', async () => {
    const { session, open, parent, root, memory, store } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.pause(prefix)
    const record = await session.settle(paused)
    await session.close()
    vi.spyOn(parent, 'queryPermission').mockResolvedValueOnce('prompt')
    const prompt = vi.spyOn(parent, 'requestPermission').mockResolvedValueOnce('denied')
    await expect(discardFSATask(record, store)).rejects.toMatchObject({ fault: { code: 'permission-denied' } })
    expect(prompt).toHaveBeenCalledOnce()
    vi.spyOn(root, 'removeEntry').mockRejectedValueOnce(new DOMException('disk busy', 'NoModificationAllowedError'))
    await expect(discardFSATask(record, store)).rejects.toMatchObject({ name: 'NoModificationAllowedError' })
    expect(await memory.getFile(session.taskId, 'large')).toBeDefined()
    expect([...(await root.getFileHandle('large')).bytes]).toEqual([1, 2])
    await discardFSATask(record, store)
    expect(await memory.getTask(session.taskId)).toBeUndefined()
    expect(parent.children.has('Folder')).toBe(false)
    await discardFSATask(record, store)
    expect(prompt).toHaveBeenCalledOnce()
  })

  it('keeps partial FSA settlement retryable after permission-denied cleanup and preserves completed files on retry', async () => {
    const { session, open, parent, root, memory, store } = await openFolderFixture()
    const saved = await open('saved')
    const savedBytes = Uint8Array.of(1, 2, 3, 4, 5, 6, 7, 8)
    await saved.writeAt(0n, savedBytes)
    await saved.commit([byteRange(0n, 8n)])

    const unfinished = await session.transferOutput.openFile({ ...request, path: ['nested', 'large'] }, signal)
    await unfinished.writeAt(0n, Uint8Array.of(9, 8))
    await unfinished.pause(prefix)

    const nested = await root.getDirectoryHandle('nested')
    const denyRemove = vi.spyOn(nested, 'removeEntry').mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'))
    const record = await session.settle({
      ...paused, status: 'partial', partialReason: 'stopped', completedFiles: 1n, completedBytes: 8n,
    })
    await session.close()
    expect(denyRemove).toHaveBeenCalledOnce()

    expect(record.lifecycle).toMatchObject({ kind: 'partial', reason: 'stopped', savedFiles: 1n, failedFiles: 0n, cleanupPending: true })
    expect(actionsForState(record.lifecycle, 'fsa')).toEqual(['discard'])
    expect(canForgetState(record.lifecycle, 'fsa')).toBe(true)
    expect(nested.children.has('large')).toBe(true)
    expect(await memory.getFile(session.taskId, 'large')).toBeDefined()

    // Before permissions are restored, discard fails closed and preserves both retry state and completed files.
    vi.spyOn(parent, 'queryPermission').mockResolvedValueOnce('prompt')
    vi.spyOn(parent, 'requestPermission').mockResolvedValueOnce('denied')
    await expect(discardFSATask(record, store)).rejects.toMatchObject({ fault: { code: 'permission-denied' } })
    expect(await memory.getTask(session.taskId)).toBeDefined()
    expect(nested.children.has('large')).toBe(true)

    // Once directory permission is restored, retrying discard removes the unfinished file and empty parent while keeping completed files.
    await discardFSATask(record, store)
    expect(root.children.has('nested')).toBe(false)
    expect([...(await root.getFileHandle('saved')).bytes]).toEqual([...savedBytes])
    expect(await memory.getTask(session.taskId)).toBeUndefined()
    expect(await memory.listTaskFiles(session.taskId)).toEqual([])
  })

  it.each(['clean', 'externally-modified'] as const)('clears cleanupPending on partial settlement when unfinished files are %s', async mode => {
    const { session, open, root, memory } = await openFolderFixture()
    const saved = await open('saved')
    await saved.writeAt(0n, new Uint8Array(8).fill(3))
    await saved.commit([byteRange(0n, 8n)])

    const unfinished = await open('large')
    await unfinished.writeAt(0n, Uint8Array.of(1, 2))
    await unfinished.pause(prefix)
    if (mode === 'externally-modified') {
      ;(await root.getFileHandle('large')).overwriteExternally(Uint8Array.of(7, 7, 7))
    }

    const record = await session.settle({
      ...paused, status: 'partial', partialReason: 'stopped', completedFiles: 1n, completedBytes: 8n,
    })
    await session.close()

    expect(record.lifecycle.kind).toBe('partial')
    expect(record.lifecycle.kind === 'partial' ? record.lifecycle.cleanupPending : undefined).toBeUndefined()
    expect(actionsForState(record.lifecycle, 'fsa')).toEqual(['forget'])
    expect(root.children.has('saved')).toBe(true)
    expect(root.children.has('large')).toBe(mode === 'externally-modified')
    if (mode === 'clean') {
      expect((await memory.listTaskFiles(session.taskId)).map(row => row.fileId)).toEqual(['saved'])
    }
  })
})

describe('FSA cross-tab reopen authority', () => {
  it('rejects reopening an FSA task deleted or settled in another tab before prompting or recreating directories', async () => {
    const { session, open, parent, store, memory } = await openFolderFixture()
    const file = await open('large')
    await file.writeAt(0n, Uint8Array.of(1, 2))
    await file.pause(prefix)
    const stalePaused = await session.settle(paused)
    await session.close()

    await discardFSATask(stalePaused, store)
    expect(parent.children.has('Folder')).toBe(false)
    expect(await memory.getTask(session.taskId)).toBeUndefined()

    const querySpy = vi.spyOn(parent, 'queryPermission')
    const requestSpy = vi.spyOn(parent, 'requestPermission')
    let held = false
    const locks = {
      request: async (_name: string, _options: unknown, fn: (lock: object | null) => Promise<void>) => {
        if (held) return fn(null)
        held = true
        try { await fn({}) } finally { held = false }
      },
    } as unknown as LockManager
    await expect(reopenFSASession({
      task: stalePaused, store, locks, allowPermissionPrompt: true,
    })).rejects.toMatchObject({ name: 'NotFoundError' })
    expect(held).toBe(false)
    expect(querySpy).not.toHaveBeenCalled()
    expect(requestSpy).not.toHaveBeenCalled()
    expect(parent.children.has('Folder')).toBe(false)
    expect(await memory.getTask(session.taskId)).toBeUndefined()

    // A task settled to `saved` in another tab must also refuse reopening with a stale paused snapshot.
    const f2 = await openFolderFixture()
    const w2 = await f2.open('large')
    await w2.writeAt(0n, Uint8Array.of(1, 2))
    await w2.pause(prefix)
    const stalePaused2 = await f2.session.settle(paused)
    await f2.session.close()
    const tabB = await reopenFSASession({ task: stalePaused2, store: f2.store, allowPermissionPrompt: false })
    const wb = await tabB.transferOutput.openFile(request, signal)
    await wb.writeAt(2n, Uint8Array.of(3, 4, 5, 6, 7, 8))
    await wb.commit([byteRange(0n, 8n)])
    const saved = await tabB.settle({ ...paused, status: 'completed', completedFiles: 1n, completedBytes: 8n })
    await tabB.close()
    expect(saved.lifecycle.kind).toBe('saved')

    await expect(reopenFSASession({
      task: stalePaused2, store: f2.store, allowPermissionPrompt: true,
    })).rejects.toMatchObject({ name: 'InvalidStateError' })
    expect(await f2.memory.getTask(f2.session.taskId)).toEqual(saved)
  })
})

describe('FSA native close recovery', () => {
  const limit = 128 * 1024
  const cases = [
    { size: limit, destination: 'original', retry: true },
    { size: limit + 1, destination: 'original', retry: false },
    { size: 8, destination: 'changed', retry: false },
    { size: 8, destination: 'missing', retry: false },
    { size: 8, destination: 'checkpoint', retry: false },
    { size: 8, destination: 'aborted', retry: false },
    { size: 8, destination: 'cancel-after-removal', retry: true },
    { size: 8, destination: 'different-error', retry: false },
  ] as const
  it.each(cases)('reports safe removal=$retry for a $size-byte file whose destination is $destination', async ({ size, destination, retry }) => {
    const { session, root, store } = await openFolderFixture()
    const controller = new AbortController()
    const file = await session.transferOutput.openFile({ ...request, exactSize: BigInt(size) }, controller.signal)
    const handle = await root.getFileHandle('large')
    if (destination === 'checkpoint') {
      await file.writeAt(0n, Uint8Array.of(1, 2))
      await file.checkpoint(prefix, 'disconnect')
    }
    const create = handle.createWritable.bind(handle)
    if (destination === 'cancel-after-removal') {
      const remove = root.removeEntry.bind(root)
      vi.spyOn(root, 'removeEntry').mockImplementationOnce(async name => {
        await remove(name)
        controller.abort()
      })
    }
    const cause = new DOMException('native close failed', destination === 'different-error' ? 'UnknownError' : 'InvalidStateError')
    vi.spyOn(handle, 'createWritable').mockImplementationOnce(async options => ({
      ...await create(options),
      close: async () => {
        if (destination === 'changed') handle.overwriteExternally(Uint8Array.of(7, 8))
        if (destination === 'missing') await root.removeEntry('large')
        if (destination === 'aborted') controller.abort()
        throw cause
      },
    }))
    await file.writeAt(BigInt(size - 1), Uint8Array.of(3))
    const failure = await file.commit([byteRange(0n, BigInt(size))]).catch((cause: unknown) => cause)
    expect(failure).toMatchObject({ cause })
    expect(failure instanceof RetryableFilePublishError).toBe(retry)
    if (retry) {
      expect(root.children.has('large')).toBe(false)
      expect(await store.getFile(session.taskId, 'large')).toBeUndefined()
    }
    await file.abort()
    if (destination === 'changed') expect([...(await root.getFileHandle('large')).bytes]).toEqual([7, 8])
    if (destination === 'checkpoint') {
      expect([...(await root.getFileHandle('large')).bytes]).toEqual([1, 2])
      expect((await store.getFile(session.taskId, 'large'))?.completedRanges).toEqual([[0n, 2n]])
    }
    await session.close()
  })

  it('propagates an inconclusive root probe without creating a directory or recording a task', async () => {
    const { session, parent, memory, store } = await openFolderFixture()
    const cause = new DOMException('inconclusive lookup', 'InvalidStateError')
    vi.spyOn(parent, 'getFileHandle').mockRejectedValueOnce(cause)
    const id = 'second'
    await expect(openNewFSASession({
      task: {
        taskId: id, selectionKey: 'selection', selection: { shareInstance: 's', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        artifact: { kind: 'directory-tree', name: 'Second' }, lifecycle: initialReceiveState(id),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle, store,
    })).rejects.toBe(cause)
    expect(parent.children.has('Second')).toBe(false)
    expect(await memory.getTask(id)).toBeUndefined()
    await session.close()
  })
})
