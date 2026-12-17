import { describe, expect, it, vi } from 'vitest'
import { byteRange } from '../../src/content/geometry'
import { discardFSATask, openNewFSASession, reopenFSASession } from '../../src/output/backends/fsa'
import { requiresSafeComponent, retainsFSAReservationClaim } from '../../src/output/backends/fsa-reservation'
import { loadFSARestorePlan } from '../../src/output/backends/fsa-restore'
import { deterministicSafeCandidates } from '../../src/output/backends/safe-name'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import type { ReceiveStore } from '../../src/output/store/database'
import type { ReceiveTaskRecord } from '../../src/output/store/types'
import {
  FaultDomain,
  FaultScope,
  FileDestinationConflictError,
  OutputFaultCode,
  TransferFaultError,
  classifyNativeError,
  isPermissionDeniedError,
  outputFault,
} from '../../src/transfer/fault'
import type { SettledTransferJobResult } from '../../src/transfer/job'
import { initialReceiveState, transitionReceiveState, type SafeRenamedSummary } from '../../src/transfer/state'
import { FakeDirectoryHandle, FakeFileHandle, MemoryReceiveStore } from './fsa-fixture'

const pausedEmpty: SettledTransferJobResult = {
  status: 'paused',
  pauseReason: 'user',
  completedFiles: 0n,
  completedBytes: 0n,
  discoveredFiles: 0n,
  discoveredBytes: 0n,
  discoveryComplete: false,
  failedFiles: 0n,
  failedDirectories: 0n,
}

function folderTask(taskId: string, name = 'Photos') {
  return {
    taskId,
    selection: { shareInstance: `share-${taskId}`, syntheticRoot: 'root', defaultSelected: true, rules: [] },
    selectionKey: `sel-${taskId}`,
    artifact: { kind: 'directory-tree' as const, name },
    lifecycle: initialReceiveState(taskId),
  }
}

function singleFileTask(taskId: string, name: string) {
  return {
    taskId,
    selection: { shareInstance: `share-${taskId}`, syntheticRoot: 'root', defaultSelected: true, rules: [] },
    selectionKey: `sel-${taskId}`,
    artifact: { kind: 'directory-tree' as const, name, singleFileId: `file-${taskId}` },
    lifecycle: initialReceiveState(taskId),
  }
}

function reservedNameOf(record: ReceiveTaskRecord | undefined): string {
  return record?.target.kind === 'fsa' ? record.target.reservedName : ''
}

function makeBlockingLockManager(): LockManager {
  const queues = new Map<string, Promise<void>>()
  const held = new Set<string>()
  return {
    request: async (
      name: string,
      options: LockOptions,
      callback: (lock: Lock | null) => Promise<unknown>,
    ) => {
      if (options.ifAvailable && held.has(name)) return callback(null)
      const previous = queues.get(name) ?? Promise.resolve()
      let release!: () => void
      const current = new Promise<void>(resolve => { release = resolve })
      queues.set(name, current)
      await previous
      held.add(name)
      try {
        return await callback({ name, mode: options.mode ?? 'exclusive' })
      } finally {
        held.delete(name)
        release()
      }
    },
  } as unknown as LockManager
}

describe('FSA cross-task top-level reservation claims', () => {
  it('avoids colliding with a paused task whose directory was deleted externally so discard and resume stay isolated', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const traces: OutputTraceEvent[] = []

    const sessionA = await openNewFSASession({
      task: folderTask('task-a', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const pausedA = await sessionA.settle(pausedEmpty)
    await sessionA.close()

    // User manually deletes the empty reserved directory while task A remains paused in IndexedDB.
    await parent.removeEntry('Photos')
    expect(parent.children.has('Photos')).toBe(false)

    // Starting task B for the same name must skip the claimed slot rather than adopting "Photos".
    const sessionB = await openNewFSASession({
      task: folderTask('task-b', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      diagnostics: { backend: 'file_system_access', trace: { current: event => traces.push(event) } },
    })
    expect(reservedNameOf(sessionB.record)).toBe('Photos (1)')
    expect(parent.children.has('Photos')).toBe(false)
    expect(parent.children.has('Photos (1)')).toBe(true)
    expect(traces).toContainEqual({
      eventName: 'output_reservation',
      payload: {
        backend: 'file_system_access',
        task_id: 'task-b',
        transition: 'acquired',
        collision_index: 1,
        skipped_claimed_names: 1,
      },
    })

    // Discarding task A must not delete task B's newly created empty directory.
    await discardFSATask(pausedA, store as unknown as ReceiveStore)
    expect(parent.children.has('Photos (1)')).toBe(true)
    expect(await store.getTask('task-a')).toBeUndefined()

    // Task B can continue writing normally in its isolated directory.
    const fileB = await sessionB.transferOutput.openFile({
      fileId: 'b1', path: ['b.jpg'], sourcePath: ['Photos', 'b.jpg'], revision: 'rev-b', exactSize: 3n,
    }, new AbortController().signal)
    await fileB.writeAt(0n, Uint8Array.of(4, 5, 6))
    await fileB.commit([byteRange(0n, 3n)])
    await sessionB.close()

    const dirB = parent.children.get('Photos (1)') as FakeDirectoryHandle
    expect([...(dirB.children.get('b.jpg') as FakeFileHandle).bytes]).toEqual([4, 5, 6])
  })

  it('keeps resumed task A and sibling task B in distinct directories when task A directory was deleted', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)

    const sessionA = await openNewFSASession({
      task: folderTask('task-a', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const pausedA = await sessionA.settle(pausedEmpty)
    await sessionA.close()

    await parent.removeEntry('Photos')

    const sessionB = await openNewFSASession({
      task: folderTask('task-b', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(sessionB.record)).toBe('Photos (1)')

    const resumedA = await reopenFSASession({
      task: pausedA,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
    })
    const fileA = await resumedA.transferOutput.openFile({
      fileId: 'a1', path: ['a.jpg'], sourcePath: ['Photos', 'a.jpg'], revision: 'rev-a', exactSize: 2n,
    }, new AbortController().signal)
    await fileA.writeAt(0n, Uint8Array.of(1, 2))
    await fileA.commit([byteRange(0n, 2n)])
    await resumedA.close()
    await sessionB.close()

    const dirA = parent.children.get('Photos') as FakeDirectoryHandle
    const dirB = parent.children.get('Photos (1)') as FakeDirectoryHandle
    expect([...(dirA.children.get('a.jpg') as FakeFileHandle).bytes]).toEqual([1, 2])
    expect(dirB.children.size).toBe(0)
  })

  it('deduplicates across case-folded aliases, Unicode forms, and file-versus-folder kinds', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)

    const folderA = await openNewFSASession({
      task: folderTask('dir-claim', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    await folderA.settle(pausedEmpty)
    await folderA.close()
    await parent.removeEntry('Photos')

    // Case-folded single-file task collides with the paused directory claim and advances to "photos (1)".
    const fileB = await openNewFSASession({
      task: singleFileTask('file-claim', 'photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(fileB.record)).toBe('photos (1)')
    await fileB.settle(pausedEmpty)
    await fileB.close()
    await parent.removeEntry('photos (1)')

    // Another folder task requesting "PHOTOS" must skip both case-folded claims in IndexedDB.
    const folderC = await openNewFSASession({
      task: folderTask('dir-claim-2', 'PHOTOS'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(folderC.record)).toBe('PHOTOS (2)')
    await folderC.close()

    // Unicode NFD vs NFC normalization folds to the same collision key.
    const composed = await openNewFSASession({
      task: folderTask('unicode-nfc', 'Caf\u00e9'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    await composed.settle(pausedEmpty)
    await composed.close()
    await parent.removeEntry('Caf\u00e9')

    const decomposed = await openNewFSASession({
      task: folderTask('unicode-nfd', 'Cafe\u0301'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(decomposed.record)).toBe('Cafe\u0301 (1)')
    await decomposed.close()
  })
})

describe('FSA reservation claim lifecycle', () => {
  it('retains claims only for lifecycles that can still reopen or discard the reserved slot', async () => {
    const base = initialReceiveState('state-check')
    expect(retainsFSAReservationClaim(base)).toBe(true)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, { kind: 'downloading' }))).toBe(true)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, {
      kind: 'paused', reason: 'user', completedFiles: 0n, completedBytes: 0n, retainedBytes: 0n,
    }))).toBe(true)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, {
      kind: 'failed', reason: 'cancelled', cleanupPending: true,
    }))).toBe(true)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, { kind: 'failed', reason: 'cancelled' }))).toBe(false)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, {
      kind: 'partial', reason: 'failures', savedFiles: 1n, failedFiles: 1n, cleanupPending: true,
    }))).toBe(true)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, {
      kind: 'partial', reason: 'failures', savedFiles: 1n, failedFiles: 1n,
    }))).toBe(false)
    expect(retainsFSAReservationClaim(transitionReceiveState(base, {
      kind: 'saved', savedFiles: 1n, savedBytes: 4n,
    }))).toBe(false)

    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)

    // 1. A saved task whose folder was deleted externally releases the name for reuse.
    const savedSession = await openNewFSASession({
      task: folderTask('saved-task', 'ReleaseMe'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    await savedSession.settle({
      status: 'completed', completedFiles: 0n, completedBytes: 0n,
      discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await savedSession.close()
    await parent.removeEntry('ReleaseMe')

    const reusedAfterSaved = await openNewFSASession({
      task: folderTask('after-saved', 'ReleaseMe'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(reusedAfterSaved.record)).toBe('ReleaseMe')
    await reusedAfterSaved.close()

    // 2. A settled partial task without cleanupPending releases the name; cleanupPending retains it.
    const partialClean = await openNewFSASession({
      task: folderTask('partial-clean', 'PartialClean'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const cleanFile = await partialClean.transferOutput.openFile({
      fileId: 'c1', path: ['ok.bin'], sourcePath: ['PartialClean', 'ok.bin'], revision: 'r1', exactSize: 2n,
    }, new AbortController().signal)
    await cleanFile.writeAt(0n, Uint8Array.of(1, 2))
    await cleanFile.commit([byteRange(0n, 2n)])
    const cleanRecord = await partialClean.settle({
      status: 'partial', partialReason: 'failures', completedFiles: 1n, completedBytes: 2n,
      discoveredFiles: 2n, discoveredBytes: 4n, discoveryComplete: true, failedFiles: 1n, failedDirectories: 0n,
    })
    await partialClean.close()
    expect(cleanRecord.lifecycle.kind === 'partial' && cleanRecord.lifecycle.cleanupPending).toBeUndefined()
    await parent.removeEntry('PartialClean', { recursive: true })

    const reusedAfterCleanPartial = await openNewFSASession({
      task: folderTask('after-partial-clean', 'PartialClean'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(reusedAfterCleanPartial.record)).toBe('PartialClean')
    await reusedAfterCleanPartial.close()

    const partialPending = await openNewFSASession({
      task: folderTask('partial-pending', 'PartialPending'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const doneFile = await partialPending.transferOutput.openFile({
      fileId: 'p1', path: ['ok.bin'], sourcePath: ['PartialPending', 'ok.bin'], revision: 'r1', exactSize: 2n,
    }, new AbortController().signal)
    await doneFile.writeAt(0n, Uint8Array.of(1, 2))
    await doneFile.commit([byteRange(0n, 2n)])
    const stuckFile = await partialPending.transferOutput.openFile({
      fileId: 'p2', path: ['stuck.bin'], sourcePath: ['PartialPending', 'stuck.bin'], revision: 'r2', exactSize: 4n,
    }, new AbortController().signal)
    await stuckFile.writeAt(0n, Uint8Array.of(9, 8))
    await stuckFile.pause([byteRange(0n, 2n)])
    const pendingDir = parent.children.get('PartialPending') as FakeDirectoryHandle
    vi.spyOn(pendingDir, 'removeEntry').mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'))
    const pendingRecord = await partialPending.settle({
      status: 'partial', partialReason: 'failures', completedFiles: 1n, completedBytes: 2n,
      discoveredFiles: 2n, discoveredBytes: 6n, discoveryComplete: true, failedFiles: 1n, failedDirectories: 0n,
    })
    await partialPending.close()
    expect(pendingRecord.lifecycle).toMatchObject({ kind: 'partial', cleanupPending: true })
    await parent.removeEntry('PartialPending', { recursive: true })

    const blockedByPending = await openNewFSASession({
      task: folderTask('after-partial-pending', 'PartialPending'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(blockedByPending.record)).toBe('PartialPending (1)')
    await blockedByPending.close()

    // 3a. A cleanly settled failed task already removed its disk entry, so the name is immediately reusable.
    const failedSession = await openNewFSASession({
      task: folderTask('failed-task', 'RetryFolder'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const failedRecord = await failedSession.settle({
      status: 'stopped', completedFiles: 0n, completedBytes: 0n,
      discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await failedSession.close()
    expect(parent.children.has('RetryFolder')).toBe(false)
    expect(failedRecord.lifecycle.kind === 'failed' ? failedRecord.lifecycle.cleanupPending : undefined).toBeUndefined()

    const reusedAfterFailed = await openNewFSASession({
      task: folderTask('sibling-after-failed', 'RetryFolder'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(reusedAfterFailed.record)).toBe('RetryFolder')
    // Discarding a stale snapshot of the already-cleaned failed task must never touch the sibling's folder.
    await discardFSATask(failedRecord, store as unknown as ReceiveStore)
    expect(parent.children.has('RetryFolder')).toBe(true)
    await reusedAfterFailed.close()

    // 3b. A failed task whose terminal cleanup was deferred retains its claim until discarded.
    const deferredSession = await openNewFSASession({
      task: folderTask('failed-pending-task', 'DeferredFolder'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    vi.spyOn(parent, 'removeEntry').mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'))
    const deferredRecord = await deferredSession.settle({
      status: 'stopped', completedFiles: 0n, completedBytes: 0n,
      discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await deferredSession.close()
    expect(deferredRecord.lifecycle).toMatchObject({ kind: 'failed', reason: 'cancelled', cleanupPending: true })
    await parent.removeEntry('DeferredFolder')

    const siblingWhilePending = await openNewFSASession({
      task: folderTask('sibling-while-failed-pending', 'DeferredFolder'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(siblingWhilePending.record)).toBe('DeferredFolder (1)')
    await discardFSATask(deferredRecord, store as unknown as ReceiveStore)
    expect(parent.children.has('DeferredFolder (1)')).toBe(true)
    await siblingWhilePending.close()

    // Once the cleanup-pending failed task is discarded, the original name becomes available again.
    const afterDiscard = await openNewFSASession({
      task: folderTask('after-failed-discard', 'DeferredFolder'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(reservedNameOf(afterDiscard.record)).toBe('DeferredFolder')
    await afterDiscard.close()
  })

  it('scopes claims to the same parent directory and tolerates stale historical parent handles', async () => {
    const store = new MemoryReceiveStore()
    const downloads = new FakeDirectoryHandle('Downloads', store.events)
    const desktop = new FakeDirectoryHandle('Desktop', store.events)

    const otherDirSession = await openNewFSASession({
      task: folderTask('other-parent', 'Photos'),
      parentHandle: desktop as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    await otherDirSession.settle(pausedEmpty)
    await otherDirSession.close()
    await desktop.removeEntry('Photos')

    // A stale record whose handle throws during isSameEntry must not block new allocations.
    const brokenHandle = {
      kind: 'directory',
      name: 'Stale',
      isSameEntry: async () => { throw new DOMException('stale handle', 'NotFoundError') },
    } as unknown as FileSystemDirectoryHandle
    await store.putTask({
      taskId: 'stale-task',
      shareInstance: 'share-stale',
      selectionKey: 'sel-stale',
      selection: { shareInstance: 'share-stale', syntheticRoot: 'root', defaultSelected: true, rules: [] },
      artifact: { kind: 'directory-tree', name: 'Photos' },
      backend: 'fsa',
      lifecycle: transitionReceiveState(initialReceiveState('stale-task'), {
        kind: 'paused', reason: 'user', completedFiles: 0n, completedBytes: 0n, retainedBytes: 0n,
      }),
      target: {
        kind: 'fsa',
        parentHandle: brokenHandle,
        reservedName: 'Photos',
        collisionIndex: 0,
        singleFile: false,
        reservedAtMs: Date.now() - 10_000,
      },
      updatedAt: Date.now() - 10_000,
    })

    const isSameSpy = vi.spyOn(downloads, 'isSameEntry').mockImplementation(async other => {
      if (other === brokenHandle) throw new DOMException('stale handle', 'NotFoundError')
      return other instanceof FakeDirectoryHandle && other.path === downloads.path
    })

    const session = await openNewFSASession({
      task: folderTask('downloads-task', 'Photos'),
      parentHandle: downloads as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(isSameSpy).toHaveBeenCalled()
    expect(reservedNameOf(session.record)).toBe('Photos')
    await session.close()
  })

  it('rolls back a failed putTask inside the reservation lock before a waiting task allocates the slot', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const locks = makeBlockingLockManager()

    let releaseFirstPut!: () => void
    const firstPutStarted = new Promise<void>(resolve => {
      const originalPut = store.putTask.bind(store)
      vi.spyOn(store, 'putTask').mockImplementation(async record => {
        if (record.taskId === 'failing-open') {
          resolve()
          await new Promise<void>(done => { releaseFirstPut = done })
          throw new DOMException('quota', 'QuotaExceededError')
        }
        return originalPut(record)
      })
    })

    const firstOpen = openNewFSASession({
      task: folderTask('failing-open', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      locks,
    })
    await firstPutStarted

    // While failing-open is paused inside putTask, second-open queues behind the reservation lock.
    const secondOpen = openNewFSASession({
      task: folderTask('second-open', 'Photos'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      locks,
    })
    releaseFirstPut()

    await expect(firstOpen).rejects.toMatchObject({ name: 'QuotaExceededError' })
    const second = await secondOpen
    expect(reservedNameOf(second.record)).toBe('Photos')
    expect(parent.children.has('Photos')).toBe(true)
    expect(parent.children.has('Photos (1)')).toBe(false)
    await second.close()
  })
})

describe('FSA write-path SecurityError safe-name fallback and permission boundaries', () => {
  it('classifies SecurityError as safe-component fallback while keeping NotAllowedError as permission loss', () => {
    expect(requiresSafeComponent(new TypeError('Name is not allowed'))).toBe(true)
    expect(requiresSafeComponent(new DOMException('mismatch', 'TypeMismatchError'))).toBe(true)
    expect(requiresSafeComponent(new DOMException('write policy', 'SecurityError'))).toBe(true)
    expect(requiresSafeComponent(new DOMException('denied', 'NotAllowedError'))).toBe(false)
  })

  it('safe-renames .git/hooks and .git/config on write-policy SecurityError, survives pause/resume, and builds restorable plans', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const signal = new AbortController().signal

    const origGetDir = FakeDirectoryHandle.prototype.getDirectoryHandle
    const origGetFile = FakeDirectoryHandle.prototype.getFileHandle
    const dirSpy = vi.spyOn(FakeDirectoryHandle.prototype, 'getDirectoryHandle').mockImplementation(
      async function (this: FakeDirectoryHandle, name, options) {
        if (options?.create && this.path.endsWith('/.git') && name === 'hooks') {
          throw new DOMException('Blocked by write-path policy', 'SecurityError')
        }
        return origGetDir.call(this, name, options)
      },
    )
    const fileSpy = vi.spyOn(FakeDirectoryHandle.prototype, 'getFileHandle').mockImplementation(
      async function (this: FakeDirectoryHandle, name, options) {
        if (options?.create && this.path.endsWith('/.git') && name === 'config') {
          throw new DOMException('Blocked by write-path policy', 'SecurityError')
        }
        return origGetFile.call(this, name, options)
      },
    )

    try {
      const run1 = await openNewFSASession({
        task: folderTask('git-repo', 'Repo'),
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store: store as unknown as ReceiveStore,
      })
      const liveSummaries: SafeRenamedSummary[] = []
      run1.subscribeSafeRenamed?.(summary => { liveSummaries.push(summary) })

      await run1.transferOutput.ensureDirectory!({ directoryId: 'd-git', path: ['.git'] }, signal)
      await run1.transferOutput.ensureDirectory!({ directoryId: 'd-hooks', path: ['.git', 'hooks'] }, signal)

      const hookFile = await run1.transferOutput.openFile({
        fileId: 'f-hook',
        path: ['.git', 'hooks', 'pre-commit'],
        sourcePath: ['Repo', '.git', 'hooks', 'pre-commit'],
        revision: 'rev-1',
        exactSize: 4n,
      }, signal)
      await hookFile.writeAt(0n, Uint8Array.of(1, 2, 3, 4))
      await hookFile.commit([byteRange(0n, 4n)])

      const configPart1 = await run1.transferOutput.openFile({
        fileId: 'f-config',
        path: ['.git', 'config'],
        sourcePath: ['Repo', '.git', 'config'],
        revision: 'rev-2',
        exactSize: 4n,
      }, signal)
      await configPart1.writeAt(0n, Uint8Array.of(5, 6))
      await configPart1.pause([byteRange(0n, 2n)])

      expect(liveSummaries.at(-1)?.count).toBe(2)

      const paused = await run1.settle({
        status: 'paused', pauseReason: 'user', completedFiles: 1n, completedBytes: 4n,
        discoveredFiles: 2n, discoveredBytes: 8n, discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
      })
      await run1.close()

      const run2 = await reopenFSASession({
        task: paused,
        store: store as unknown as ReceiveStore,
        allowPermissionPrompt: false,
      })
      const configPart2 = await run2.transferOutput.openFile({
        fileId: 'f-config',
        path: ['.git', 'config'],
        sourcePath: ['Repo', '.git', 'config'],
        revision: 'rev-2',
        exactSize: 4n,
      }, signal)
      await configPart2.writeAt(2n, Uint8Array.of(7, 8))
      await configPart2.commit([byteRange(0n, 4n)])
      await run2.settle({
        status: 'completed', completedFiles: 2n, completedBytes: 8n,
        discoveredFiles: 2n, discoveredBytes: 8n, discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
      })
      await run2.close()

      const [safeHooks] = await deterministicSafeCandidates({
        taskId: 'git-repo', logicalPath: ['.git', 'hooks'], entryKind: 'directory',
      })
      const [safeConfig] = await deterministicSafeCandidates({
        taskId: 'git-repo', logicalPath: ['.git', 'config'], entryKind: 'file',
      })

      const repoDir = parent.children.get('Repo') as FakeDirectoryHandle
      const gitDir = repoDir.children.get('.git') as FakeDirectoryHandle
      expect(gitDir.children.has('hooks')).toBe(false)
      expect(gitDir.children.has('config')).toBe(false)
      expect([...((gitDir.children.get(safeHooks) as FakeDirectoryHandle).children.get('pre-commit') as FakeFileHandle).bytes]).toEqual([1, 2, 3, 4])
      expect([...(gitDir.children.get(safeConfig) as FakeFileHandle).bytes]).toEqual([5, 6, 7, 8])

      for (const platform of ['windows', 'posix'] as const) {
        const plan = await loadFSARestorePlan(store as unknown as ReceiveStore, 'git-repo', platform)
        expect(plan.unsupported).toEqual([])
        expect(plan.restorable.map(step => [step.kind, step.fromName, step.toName])).toEqual([
          ['file', safeConfig, 'config'],
          ['directory', safeHooks, 'hooks'],
        ])
      }
    } finally {
      dirSpy.mockRestore()
      fileSpy.mockRestore()
    }
  })

  it('safe-renames SecurityError-blocked root reservations and stops immediately on blanket directory SecurityError', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const origGetDir = parent.getDirectoryHandle.bind(parent)
    vi.spyOn(parent, 'getDirectoryHandle').mockImplementation(async (name, options) => {
      if (options?.create && name === '.git') {
        throw new DOMException('Blocked root .git creation', 'SecurityError')
      }
      return origGetDir(name, options)
    })

    const session = await openNewFSASession({
      task: folderTask('root-git', '.git'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const [expectedRoot] = await deterministicSafeCandidates({
      taskId: 'root-git', logicalPath: ['.git'], entryKind: 'directory', collisionIndex: 0,
    })
    expect(reservedNameOf(session.record)).toBe(expectedRoot)
    expect(parent.children.has(expectedRoot)).toBe(true)
    await session.close()

    // Blanket SecurityError on every candidate must surface SecurityError immediately instead of looping 1000 times into TargetCollision.
    const blockedParent = new FakeDirectoryHandle('Blocked', store.events)
    const blockedGetDir = vi.spyOn(blockedParent, 'getDirectoryHandle').mockRejectedValue(
      new DOMException('Directory is restricted', 'SecurityError'),
    )
    const blockedGetFile = vi.spyOn(blockedParent, 'getFileHandle').mockRejectedValue(
      new DOMException('Directory is restricted', 'SecurityError'),
    )
    await expect(openNewFSASession({
      task: folderTask('blanket-sec', 'Project'),
      parentHandle: blockedParent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })).rejects.toMatchObject({ name: 'SecurityError' })
    expect(blockedGetDir.mock.calls.length + blockedGetFile.mock.calls.length).toBeLessThanOrEqual(4)
  })

  it('maps requestPermission() SecurityError (expired user activation) to PermissionDenied during reopen and discard', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: folderTask('expired-activation', 'Album'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const paused = await session.settle(pausedEmpty)
    await session.close()

    vi.spyOn(parent, 'queryPermission').mockResolvedValue('prompt')
    vi.spyOn(parent, 'requestPermission').mockRejectedValue(
      new DOMException('User activation is required to request permissions.', 'SecurityError'),
    )

    const reopenError = await reopenFSASession({
      task: paused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: true,
    }).catch((error: unknown) => error)
    expect(isPermissionDeniedError(reopenError)).toBe(true)
    expect(reopenError).toMatchObject({ fault: { code: OutputFaultCode.PermissionDenied } })

    const discardError = await discardFSATask(paused, store as unknown as ReceiveStore).catch((error: unknown) => error)
    expect(isPermissionDeniedError(discardError)).toBe(true)
    expect(discardError).toMatchObject({ fault: { code: OutputFaultCode.PermissionDenied } })
  })
})

describe('FSA single-file reserved slot reopen boundaries', () => {
  it('maps direct and raced single-file TypeMismatchError to FileDestinationConflictError without safe-renaming or drifting reservedName', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const signal = new AbortController().signal
    const traces: OutputTraceEvent[] = []
    const diagnostics = {
      backend: 'file_system_access' as const,
      trace: { current: (event: OutputTraceEvent) => traces.push(event) },
    }

    // 1. Direct TypeMismatchError: reserved single-file placeholder replaced with a directory before reopen.
    const initial = await openNewFSASession({
      task: singleFileTask('single-dir-conflict', 'report.pdf'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      diagnostics,
    })
    const paused = await initial.settle(pausedEmpty)
    await initial.close()

    await parent.removeEntry('report.pdf')
    const userDir = await parent.getDirectoryHandle('report.pdf', { create: true })

    const reopened = await reopenFSASession({
      task: paused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
      diagnostics,
    })
    const directError = await reopened.transferOutput.openFile({
      fileId: 'file-single-dir-conflict',
      path: ['report.pdf'],
      sourcePath: ['report.pdf'],
      revision: 'rev-1',
      exactSize: 4n,
    }, signal).catch((error: unknown) => error)

    expect(directError).toBeInstanceOf(FileDestinationConflictError)
    expect(directError).toMatchObject({
      destinationPath: 'Downloads/report.pdf',
      fault: { code: OutputFaultCode.TargetCollision },
    })
    expect((directError as Error).cause).toMatchObject({ name: 'TypeMismatchError' })
    expect(parent.children.get('report.pdf')).toBe(userDir)
    expect([...parent.children.keys()]).toEqual(['report.pdf'])
    expect(reopened.transferOutput.safeRenamedSummary?.()).toBeUndefined()
    expect(reservedNameOf(reopened.record)).toBe('report.pdf')
    const conflictTrace = traces.find(event => event.payload.transition === 'single_file_type_mismatch')
    expect(conflictTrace).toEqual({
      eventName: 'output_reservation',
      payload: {
        backend: 'file_system_access',
        task_id: 'single-dir-conflict',
        file_id: 'file-single-dir-conflict',
        transition: 'single_file_type_mismatch',
      },
    })
    expect(JSON.stringify(conflictTrace!.payload)).not.toContain('report.pdf')
    await reopened.close()

    // 2. Raced TypeMismatchError: placeholder is missing at first probe, then a directory appears before locked recreation.
    const raceInitial = await openNewFSASession({
      task: singleFileTask('single-race-conflict', 'archive.zip'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      diagnostics,
    })
    const racePaused = await raceInitial.settle(pausedEmpty)
    await raceInitial.close()
    await parent.removeEntry('archive.zip')

    const raceReopened = await reopenFSASession({
      task: racePaused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
      diagnostics,
    })
    const origGetFile = parent.getFileHandle.bind(parent)
    let injectedRace = false
    const raceSpy = vi.spyOn(parent, 'getFileHandle').mockImplementation(async (name, options) => {
      if (!injectedRace && name === 'archive.zip' && !options?.create) {
        injectedRace = true
        await parent.getDirectoryHandle('archive.zip', { create: true })
        throw new DOMException('missing', 'NotFoundError')
      }
      return origGetFile(name, options)
    })
    try {
      const raceError = await raceReopened.transferOutput.openFile({
        fileId: 'file-single-race-conflict',
        path: ['archive.zip'],
        sourcePath: ['archive.zip'],
        revision: 'rev-1',
        exactSize: 4n,
      }, signal).catch((error: unknown) => error)

      expect(raceError).toBeInstanceOf(FileDestinationConflictError)
      expect(raceError).toMatchObject({
        destinationPath: 'Downloads/archive.zip',
        fault: { code: OutputFaultCode.TargetCollision },
      })
      expect((raceError as Error).cause).toMatchObject({ name: 'TypeMismatchError' })
      expect(parent.children.get('archive.zip')).toBeInstanceOf(FakeDirectoryHandle)
      expect([...parent.children.keys()].sort()).toEqual(['archive.zip', 'report.pdf'])
      expect(raceReopened.transferOutput.safeRenamedSummary?.()).toBeUndefined()
      expect(reservedNameOf(raceReopened.record)).toBe('archive.zip')
    } finally {
      raceSpy.mockRestore()
      await raceReopened.close()
    }
  })

  it('propagates SecurityError and NotAllowedError on single-file placeholder recreation without child safe-rename drift, and cleanly recreates deleted root-renamed slots', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events, name => /\.exe$/i.test(name))
    const signal = new AbortController().signal

    // 1. Policy SecurityError during locked recreation propagates without creating a child-scoped safe-renamed orphan.
    const policyInit = await openNewFSASession({
      task: singleFileTask('single-policy-recreate', 'notes.txt'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const policyPaused = await policyInit.settle(pausedEmpty)
    await policyInit.close()
    await parent.removeEntry('notes.txt')

    const policyReopened = await reopenFSASession({
      task: policyPaused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
    })
    const origGetFile = parent.getFileHandle.bind(parent)
    const secSpy = vi.spyOn(parent, 'getFileHandle').mockImplementation(async (name, options) => {
      if (name === 'notes.txt' && options?.create) {
        throw new DOMException('Blocked by write-path policy', 'SecurityError')
      }
      return origGetFile(name, options)
    })
    try {
      await expect(policyReopened.transferOutput.openFile({
        fileId: 'file-single-policy-recreate',
        path: ['notes.txt'],
        sourcePath: ['notes.txt'],
        revision: 'rev-1',
        exactSize: 4n,
      }, signal)).rejects.toMatchObject({ name: 'SecurityError' })
      expect(parent.children.size).toBe(0)
      expect(policyReopened.transferOutput.safeRenamedSummary?.()).toBeUndefined()
      expect(reservedNameOf(policyReopened.record)).toBe('notes.txt')
    } finally {
      secSpy.mockRestore()
    }

    // 2. Permission loss (NotAllowedError) stays PermissionDenied rather than FileDestinationConflictError.
    const permSpy = vi.spyOn(parent, 'getFileHandle').mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'))
    try {
      const permError = await policyReopened.transferOutput.openFile({
        fileId: 'file-single-policy-recreate',
        path: ['notes.txt'],
        sourcePath: ['notes.txt'],
        revision: 'rev-1',
        exactSize: 4n,
      }, signal).catch((error: unknown) => error)
      expect(isPermissionDeniedError(permError)).toBe(true)
      expect(permError).not.toBeInstanceOf(FileDestinationConflictError)
    } finally {
      permSpy.mockRestore()
      await policyReopened.close()
    }

    // 3. Recreating a deleted root-safe-renamed single-file placeholder preserves reservedName, summary count, and restore plan.
    const exeInit = await openNewFSASession({
      task: singleFileTask('single-root-safe-recreate', 'setup.exe'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const [, expectedSafeName] = await deterministicSafeCandidates({
      taskId: 'single-root-safe-recreate',
      logicalPath: ['setup.exe'],
      entryKind: 'file',
      collisionIndex: 0,
    })
    expect(reservedNameOf(exeInit.record)).toBe(expectedSafeName)
    const exePaused = await exeInit.settle(pausedEmpty)
    await exeInit.close()

    await parent.removeEntry(expectedSafeName!)
    expect(parent.children.has(expectedSafeName!)).toBe(false)

    const exeReopened = await reopenFSASession({
      task: exePaused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
    })
    const writer = await exeReopened.transferOutput.openFile({
      fileId: 'file-single-root-safe-recreate',
      path: ['setup.exe'],
      sourcePath: ['setup.exe'],
      revision: 'rev-1',
      exactSize: 4n,
    }, signal)
    await writer.writeAt(0n, Uint8Array.of(1, 2, 3, 4))
    await writer.commit([byteRange(0n, 4n)])
    const saved = await exeReopened.settle({
      status: 'completed',
      completedFiles: 1n,
      completedBytes: 4n,
      discoveredFiles: 1n,
      discoveredBytes: 4n,
      discoveryComplete: true,
      failedFiles: 0n,
      failedDirectories: 0n,
    })
    await exeReopened.close()

    expect(reservedNameOf(saved)).toBe(expectedSafeName)
    expect(saved.safeRenamed?.count).toBe(1)
    expect([...(parent.children.get(expectedSafeName!) as FakeFileHandle).bytes]).toEqual([1, 2, 3, 4])
    const plan = await loadFSARestorePlan(store as unknown as ReceiveStore, 'single-root-safe-recreate', 'windows')
    expect(plan.restorable.map(step => [step.fromName, step.toName])).toEqual([[expectedSafeName, 'setup.exe']])
  })
})

describe('FSA directory root reopen boundaries', () => {
  it('maps root TypeMismatchError to a job-scoped TargetCollision, keeps the task paused and retryable, and traces type_mismatch', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const traces: OutputTraceEvent[] = []
    const diagnostics = {
      backend: 'file_system_access' as const,
      trace: { current: (event: OutputTraceEvent) => traces.push(event) },
    }

    const initial = await openNewFSASession({
      task: folderTask('dir-type-mismatch', 'Album'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
      diagnostics,
    })
    const paused = await initial.settle(pausedEmpty)
    await initial.close()

    await parent.removeEntry('Album')
    const userFile = await parent.getFileHandle('Album', { create: true })

    const reopenError = await reopenFSASession({
      task: paused,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
      diagnostics,
    }).catch((error: unknown) => error)

    expect(reopenError).toBeInstanceOf(TransferFaultError)
    expect(reopenError).not.toBeInstanceOf(FileDestinationConflictError)
    expect(reopenError).toMatchObject({
      fault: {
        domain: FaultDomain.Output,
        scope: FaultScope.Job,
        code: OutputFaultCode.TargetCollision,
      },
    })
    expect((reopenError as Error).message).toContain('Downloads/Album')
    expect((reopenError as Error).cause).toMatchObject({ name: 'TypeMismatchError' })
    expect(parent.children.get('Album')).toBe(userFile)

    const storedAfterFailure = await store.getTask('dir-type-mismatch')
    expect(storedAfterFailure?.lifecycle.kind).toBe('paused')
    expect(reservedNameOf(storedAfterFailure!)).toBe('Album')

    const failedTrace = traces.find(event => event.eventName === 'reopen' && event.payload.transition === 'failed')
    expect(failedTrace).toEqual({
      eventName: 'reopen',
      payload: {
        backend: 'file_system_access',
        task_id: 'dir-type-mismatch',
        transition: 'failed',
        error_class: 'type_mismatch',
      },
    })
    expect(JSON.stringify(failedTrace!.payload)).not.toContain('Album')

    // Permission loss at root directory open stays NotAllowedError rather than TargetCollision.
    const permSpy = vi.spyOn(parent, 'getDirectoryHandle').mockRejectedValueOnce(
      new DOMException('permission revoked', 'NotAllowedError'),
    )
    try {
      const permError = await reopenFSASession({
        task: paused,
        store: store as unknown as ReceiveStore,
        allowPermissionPrompt: false,
        diagnostics,
      }).catch((error: unknown) => error)
      expect(isPermissionDeniedError(permError)).toBe(true)
      expect(permError).not.toBeInstanceOf(TransferFaultError)
      expect(traces.at(-1)).toEqual({
        eventName: 'reopen',
        payload: {
          backend: 'file_system_access',
          task_id: 'dir-type-mismatch',
          transition: 'failed',
          error_class: 'not_allowed',
        },
      })
    } finally {
      permSpy.mockRestore()
    }

    // Moving the conflicting file aside lets the still-paused task reopen and recreate its root folder.
    await parent.removeEntry('Album')
    const reopened = await reopenFSASession({
      task: storedAfterFailure!,
      store: store as unknown as ReceiveStore,
      allowPermissionPrompt: false,
      diagnostics,
    })
    expect(parent.children.get('Album')).toBeInstanceOf(FakeDirectoryHandle)
    expect(reservedNameOf(reopened.record)).toBe('Album')
    await reopened.close()
  })

  it('classifies TypeMismatchError directly, unwraps TransferFaultError causes, and guards cyclic causes', () => {
    const raw = new DOMException('type mismatch', 'TypeMismatchError')
    expect(classifyNativeError(raw)).toBe('type_mismatch')

    const wrapped = new TransferFaultError(
      outputFault(FaultScope.Job, OutputFaultCode.TargetCollision),
      'conflict',
      { cause: raw },
    )
    expect(classifyNativeError(wrapped)).toBe('type_mismatch')

    const cyclic = new TransferFaultError(
      outputFault(FaultScope.Job, OutputFaultCode.TargetCollision),
      'cycle',
    )
    ;(cyclic as { cause: unknown }).cause = cyclic
    expect(classifyNativeError(cyclic)).toBe('unclassified')
  })
})
