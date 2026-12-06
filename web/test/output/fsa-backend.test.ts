import { assert, describe, expect, it } from 'vitest'
import type { CatalogClient } from '../../src/catalog/client'
import type { CommittedDirectory } from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { BlockLaneAttemptsError, type BlockRangeReader } from '../../src/content/broker'
import { BlockInactivityTimeoutError } from '../../src/content/scheduling/block-response-wait'
import { FileGeometry, byteRange } from '../../src/content/geometry'
import type { FileRevisionDescriptor } from '../../src/content/records'
import type { RevisionReader } from '../../src/content/session-services'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { planArtifactOffers } from '../../src/output/backends/contract'
import { discardFSATask, openNewFSASession, reopenFSASession } from '../../src/output/backends/fsa'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import type { ReceiveStore } from '../../src/output/store/database'
import type { ReceiveFileRecord } from '../../src/output/store/types'
import { inspectSelectionShape } from '../../src/transfer/discovery'
import { transferSingleFile } from '../../src/transfer/file-transfer'
import { TransferJob } from '../../src/transfer/job'
import { artifactRootPath, selectionKey, selectionSpecFromPolicy } from '../../src/transfer/selection'
import { initialReceiveState } from '../../src/transfer/state'

import { FakeDirectoryHandle, FakeFileHandle, MemoryReceiveStore } from './fsa-fixture'

describe('FSA backend safety boundaries', () => {
  it('allocates collision names, flushes before IDB checkpoint, skips fingerprint I/O on commit, verifies physical files on resume, and keeps completed and modified files on discard', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events, ['CON.txt'])
    await parent.getDirectoryHandle('Photos', { create: true })

    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-task-1',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-1',
        artifact: { kind: 'directory-tree', name: 'Photos' },
        lifecycle: initialReceiveState('fsa-task-1'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    // Existing "Photos" collided -> reserved "Photos (1)".
    const reserved = parent.children.get('Photos (1)') as FakeDirectoryHandle
    expect(reserved).toBeDefined()

    // Write file with OS-invalid name -> falls back to deterministic safe name & flushes before IDB write.
    const fileA = await session.transferOutput.openFile({
      fileId: 'f1', path: ['CON.txt'], sourcePath: ['Photos', 'CON.txt'], revision: 'rev1', exactSize: 4n,
    }, new AbortController().signal)
    await fileA.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await fileA.commit([byteRange(0n, 4n)])
    expect(session.transferOutput.safeRenamedSummary?.()?.count).toBe(1)

    // Completed files must not pay extra getFile() I/O or persist a discard fingerprint.
    const completedRow = await store.getFile('fsa-task-1', 'f1')
    expect(completedRow?.fsaDiskFingerprint).toBeUndefined()
    const physicalA = [...reserved.children.values()].find(entry => entry instanceof FakeFileHandle) as FakeFileHandle
    expect(physicalA.getFileCalls).toBe(0)
    expect(store.events.filter(event => event.startsWith('putFile:f1:'))).toEqual(['putFile:f1:completed'])

    const closeIdx = store.events.findIndex(e => e.startsWith('writer.close:'))
    const putIdx = store.events.findIndex(e => e === 'putFile:f1:completed')
    expect(closeIdx).toBeGreaterThanOrEqual(0)
    expect(putIdx).toBeGreaterThan(closeIdx)

    // Write partial second file and pause.
    const fileB = await session.transferOutput.openFile({
      fileId: 'f2', path: ['big.bin'], sourcePath: ['Photos', 'big.bin'], revision: 'rev2', exactSize: 8n,
    }, new AbortController().signal)
    await fileB.writeAt(0n, new Uint8Array([9, 8, 7, 6]))
    await fileB.pause([byteRange(0n, 4n)])
    expect((await store.getFile('fsa-task-1', 'f2'))?.fsaDiskFingerprint?.size).toBe(4)

    // Write partial third file to test external truncation rejection separately from unmodified discard.
    const fileC = await session.transferOutput.openFile({
      fileId: 'f3', path: ['truncated.bin'], sourcePath: ['Photos', 'truncated.bin'], revision: 'rev3', exactSize: 8n,
    }, new AbortController().signal)
    await fileC.writeAt(0n, new Uint8Array([5, 6, 7, 8]))
    await fileC.pause([byteRange(0n, 4n)])

    const pausedTask = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 1n, completedBytes: 4n, discoveredFiles: 3n, discoveredBytes: 20n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    // Fresh FSA sessions have no prior history and omit pre-open completion lookup.
    expect(session.transferOutput.checkCompleted).toBeUndefined()

    // Reopen: physical file for f1 is intact (checkCompleted hit), f2 is incomplete, f3 rejects stale IDB ranges if truncated.
    const reopened = await reopenFSASession({
      task: pausedTask, store: store as unknown as ReceiveStore, allowPermissionPrompt: true,
    })
    expect(await reopened.transferOutput.checkCompleted?.('f1', new AbortController().signal)).toEqual({ size: 4n })
    expect(await reopened.transferOutput.checkCompleted?.('f2', new AbortController().signal)).toBeUndefined()

    const physicalC = reserved.children.get('truncated.bin') as FakeFileHandle
    physicalC.overwriteExternally(new Uint8Array(2))
    await expect(reopened.transferOutput.openFile({
      fileId: 'f3', path: ['truncated.bin'], sourcePath: ['Photos', 'truncated.bin'], revision: 'rev3', exactSize: 8n,
    }, new AbortController().signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(physicalC.writableCalls).toEqual([false])
    await reopened.close()

    // Discard preserves completed file f1, removes verified unfinished f2, and preserves externally modified f3.
    await discardFSATask(pausedTask, store as unknown as ReceiveStore)
    expect(reserved.children.has('big.bin')).toBe(false)
    expect(reserved.children.has('truncated.bin')).toBe(true)
    expect(reserved.children.size).toBe(2)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(await store.getTask('fsa-task-1')).toBeUndefined()
  })

  it('preserves committed bytes when reopening a new file writer after checkpoint and disables periodic mid-file cuts', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-task-2',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-2',
        artifact: { kind: 'directory-tree', name: 'archive.bin', singleFileId: 'f1' },
        lifecycle: initialReceiveState('fsa-task-2'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    // FSA must not opt into periodic mid-file checkpoints that trigger O(N^2) prefix copies.
    expect(session.transferOutput.capabilities.periodicCheckpoint).toBeUndefined()

    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['archive.bin'], sourcePath: ['archive.bin'], revision: 'rev1', exactSize: 8n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([0x53, 0x54, 0x55, 0x56]))
    await file.checkpoint([byteRange(0n, 4n)], 'retry')
    await file.writeAt(4n, new Uint8Array([0x57, 0x58, 0x59, 0x5a]))
    await file.commit([byteRange(0n, 8n)])

    const physical = parent.children.get('archive.bin') as FakeFileHandle
    expect(physical.writableCalls).toEqual([false, true])
    expect([...physical.bytes]).toEqual([0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a])
    await session.close()
  })

  it('streams files larger than 16 MiB through FSA without periodic writer reopens', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-large-single-pass',
        selection: { shareInstance: 's2', syntheticRoot: 'r2', defaultSelected: true, rules: [] },
        selectionKey: 'sel-large',
        artifact: { kind: 'directory-tree', name: 'Videos' },
        lifecycle: initialReceiveState('fsa-large-single-pass'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    const mib = 1024 * 1024
    const chunkBytes = 6 * mib
    const totalSize = BigInt(chunkBytes * 3)
    const fileId = new Uint8Array(16).fill(42)
    const fileIdText = encodeBase64Url(fileId)
    const shareInstance = new Uint8Array(16).fill(7)
    const fileRevision = new Uint8Array(16).fill(9)

    const revisions: RevisionReader = {
      open: async () => {
        const descriptor: FileRevisionDescriptor = Object.freeze({
          shareInstance,
          shareInstanceId: encodeBase64Url(shareInstance),
          fileId,
          fileIdText,
          fileRevision,
          fileRevisionText: encodeBase64Url(fileRevision),
          exactSize: totalSize,
          geometry: new FileGeometry(totalSize, BigInt(chunkBytes)),
        })
        return Object.freeze({ descriptor, leaseId: new Uint8Array(16).fill(1), release: async () => undefined })
      },
    }
    const broker: BlockRangeReader = {
      readRange: async function* () {
        for (let part = 0; part < 3; part++) {
          const data = new Uint8Array(chunkBytes)
          data[0] = part + 11
          data[chunkBytes - 1] = part + 21
          yield Object.freeze({ offset: BigInt(part * chunkBytes), data })
        }
      },
    }

    const outcome = await transferSingleFile({
      revisions,
      broker,
      output: session.transferOutput,
      signal: new AbortController().signal,
      getExit: () => undefined,
    }, {
      kind: 'file',
      entry: Object.freeze({ kind: 'file', id: fileId, idText: fileIdText, name: 'clip.bin', expectedSize: totalSize }),
      relativePath: ['clip.bin'],
      sourcePath: ['Videos', 'clip.bin'],
    })
    await session.close()

    expect(outcome).toEqual({ kind: 'completed', size: totalSize })
    const reserved = parent.children.get('Videos') as FakeDirectoryHandle
    const physical = reserved.children.get('clip.bin') as FakeFileHandle
    expect(physical.writableCalls).toEqual([false])
    expect(physical.bytes.byteLength).toBe(chunkBytes * 3)
    expect(physical.bytes[0]).toBe(11)
    expect(physical.bytes[chunkBytes - 1]).toBe(21)
    expect(physical.bytes[chunkBytes]).toBe(12)
    expect(physical.bytes[chunkBytes * 2]).toBe(13)
    expect(physical.bytes[chunkBytes * 3 - 1]).toBe(23)
  })
})

describe('FSA discard safety', () => {
  it('preserves foreign user files when discarding a directory download with zero completed files', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const traces: OutputTraceEvent[] = []
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-foreign',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-foreign',
        artifact: { kind: 'directory-tree', name: 'Trip' },
        lifecycle: initialReceiveState('fsa-foreign'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['sub', 'draft.bin'], sourcePath: ['Trip', 'sub', 'draft.bin'], revision: 'rev1', exactSize: 16n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await file.pause([byteRange(0n, 4n)])
    const paused = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 16n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    const reserved = parent.children.get('Trip') as FakeDirectoryHandle
    reserved.putUserFile('user-notes.txt', new TextEncoder().encode('keep me'))

    await discardFSATask(paused, store as unknown as ReceiveStore, undefined, {
      backend: 'file_system_access',
      trace: { current: event => traces.push(event) },
    })

    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(parent.children.has('Trip')).toBe(true)
    expect(reserved.children.has('sub')).toBe(false)
    expect(reserved.children.has('user-notes.txt')).toBe(true)
    expect(await store.getTask('fsa-foreign')).toBeUndefined()
    expect(traces.at(-1)).toEqual({
      eventName: 'cleanup',
      payload: {
        backend: 'file_system_access',
        task_id: 'fsa-foreign',
        transition: 'completed',
        removed_files: 1,
        skipped_unverified_files: 0,
        removed_root: false,
      },
    })
  })

  it('cleans unfinished files under safe-renamed subdirectories and removes the result directory only when empty', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events, ['CON'])
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-safe-dir',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-safe',
        artifact: { kind: 'directory-tree', name: 'Bundle' },
        lifecycle: initialReceiveState('fsa-safe-dir'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['CON', 'part.bin'], sourcePath: ['Bundle', 'CON', 'part.bin'], revision: 'rev1', exactSize: 10n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([7, 8]))
    await file.pause([byteRange(0n, 2n)])
    const paused = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 10n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    await discardFSATask(paused, store as unknown as ReceiveStore)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(parent.children.has('Bundle')).toBe(false)
    expect(await store.getTask('fsa-safe-dir')).toBeUndefined()
  })

  it('preserves a same-name swapped user directory and replaced file even when path-based isSameEntry returns true', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-replaced-root',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-root',
        artifact: { kind: 'directory-tree', name: 'Docs' },
        lifecycle: initialReceiveState('fsa-replaced-root'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['tax.pdf'], sourcePath: ['Docs', 'tax.pdf'], revision: 'rev1', exactSize: 16n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await file.pause([byteRange(0n, 4n)])
    const paused = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 16n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    // User removes unfinished Docs/ and places their own Docs/ at the exact same path,
    // including a same-size, same-name file with a different mtime (path-based isSameEntry === true).
    await parent.removeEntry('Docs', { recursive: true })
    parent.stats.recursiveRemoveCalls = 0
    const userDocs = await parent.getDirectoryHandle('Docs', { create: true })
    userDocs.putUserFile('tax.pdf', new Uint8Array([9, 8, 7, 6]))
    userDocs.putUserFile('passport.pdf', new Uint8Array([42]))

    await discardFSATask(paused, store as unknown as ReceiveStore)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(parent.children.get('Docs')).toBe(userDocs)
    expect([...(userDocs.children.get('tax.pdf') as FakeFileHandle).bytes]).toEqual([9, 8, 7, 6])
    expect(userDocs.children.has('passport.pdf')).toBe(true)
    expect(await store.getTask('fsa-replaced-root')).toBeUndefined()
  })

  it('verifies fingerprint before deleting single-file downloads and refuses to delete unverified records', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-single',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-single',
        artifact: { kind: 'directory-tree', name: 'report.pdf', singleFileId: 'f1' },
        lifecycle: initialReceiveState('fsa-single'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['report.pdf'], sourcePath: ['report.pdf'], revision: 'rev1', exactSize: 12n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await file.pause([byteRange(0n, 4n)])
    const paused = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 12n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    const physical = parent.children.get('report.pdf') as FakeFileHandle
    physical.overwriteExternally(new TextEncoder().encode('real report'))

    await discardFSATask(paused, store as unknown as ReceiveStore)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(parent.children.has('report.pdf')).toBe(true)

    // Records missing a disk fingerprint must also be skipped rather than matched by size alone.
    const unverifiedSession = await openNewFSASession({
      task: {
        taskId: 'fsa-no-fp',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-no-fp',
        artifact: { kind: 'directory-tree', name: 'draft.bin', singleFileId: 'f2' },
        lifecycle: initialReceiveState('fsa-no-fp'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const draft = await unverifiedSession.transferOutput.openFile({
      fileId: 'f2', path: ['draft.bin'], sourcePath: ['draft.bin'], revision: 'rev2', exactSize: 8n,
    }, new AbortController().signal)
    await draft.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await draft.pause([byteRange(0n, 4n)])
    const unverifiedPaused = await unverifiedSession.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 8n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await unverifiedSession.close()

    const savedRow = (await store.getFile('fsa-no-fp', 'f2'))!
    const rowWithoutFingerprint = Object.fromEntries(
      Object.entries(savedRow).filter(([key]) => key !== 'fsaDiskFingerprint'),
    ) as unknown as ReceiveFileRecord
    await store.putFile(rowWithoutFingerprint)

    await discardFSATask(unverifiedPaused, store as unknown as ReceiveStore)
    expect(parent.children.has('draft.bin')).toBe(true)
  })

  it('never deletes a regular file when the user replaced a reserved directory with a same-name file', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-dir-to-file',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-dir-to-file',
        artifact: { kind: 'directory-tree', name: 'Backup' },
        lifecycle: initialReceiveState('fsa-dir-to-file'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const paused = await session.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 0n, discoveredBytes: 0n,
      discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    await parent.removeEntry('Backup')
    parent.putUserFile('Backup', new Uint8Array([1, 2, 3, 4]))

    await discardFSATask(paused, store as unknown as ReceiveStore)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
    expect(parent.children.get('Backup')).toBeInstanceOf(FakeFileHandle)
  })

  it('cleans fresh 0-byte placeholders and empty subdirectories on stop while preserving older pre-existing 0-byte user files', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const session = await openNewFSASession({
      task: {
        taskId: 'fsa-stop',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-stop',
        artifact: { kind: 'directory-tree', name: 'CancelMe' },
        lifecycle: initialReceiveState('fsa-stop'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })

    await session.transferOutput.ensureDirectory?.({ directoryId: 'd1', path: ['empty-sub'] }, new AbortController().signal)
    const file = await session.transferOutput.openFile({
      fileId: 'f1', path: ['nested', 'video.bin'], sourcePath: ['CancelMe', 'nested', 'video.bin'], revision: 'rev1', exactSize: 100n,
    }, new AbortController().signal)
    await file.writeAt(0n, new Uint8Array([1, 2, 3]))
    await file.abort(new DOMException('stopped', 'AbortError'))

    const stopped = await session.settle({
      status: 'stopped',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 100n,
      discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await session.close()

    expect(parent.children.has('CancelMe')).toBe(false)
    expect(await store.listTaskFiles(stopped.taskId)).toEqual([])

    await discardFSATask(stopped, store as unknown as ReceiveStore)
    expect(parent.children.has('CancelMe')).toBe(false)

    // Pre-existing older 0-byte user file in a reopened directory must survive abort().
    const reopenSession = await openNewFSASession({
      task: {
        taskId: 'fsa-reopen-abort',
        selection: { shareInstance: 's1', syntheticRoot: 'r1', defaultSelected: true, rules: [] },
        selectionKey: 'sel-reopen-abort',
        artifact: { kind: 'directory-tree', name: 'Existing' },
        lifecycle: initialReceiveState('fsa-reopen-abort'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const pausedReopen = await reopenSession.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 0n, discoveredBytes: 0n,
      discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await reopenSession.close()

    const existingDir = parent.children.get('Existing') as FakeDirectoryHandle
    existingDir.putUserFile('.gitkeep', new Uint8Array(0), Date.now() - 86_400_000)

    const reopened = await reopenFSASession({
      task: pausedReopen, store: store as unknown as ReceiveStore, allowPermissionPrompt: true,
    })
    await expect(reopened.transferOutput.openFile({
      fileId: 'f2', path: ['.gitkeep'], sourcePath: ['Existing', '.gitkeep'], revision: 'rev2', exactSize: 10n,
    }, new AbortController().signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    await reopened.close()

    expect(existingDir.children.has('.gitkeep')).toBe(true)
    expect(parent.stats.recursiveRemoveCalls).toBe(0)
  })
})

describe('FSA result-root layout integration', () => {
  const fullCaps = {
    indexedDb: true,
    fsa: true,
    opfs: true,
    portable: true,
    availableStorageBytes: 1_000_000n,
  } as const

  function makeCatalogFixture(
    entriesByDir: ReadonlyMap<string, readonly CatalogEntry[]>,
    payloadsById: ReadonlyMap<string, Uint8Array<ArrayBuffer>>,
    rootId: Uint8Array<ArrayBuffer>,
  ) {
    const shareInstance = new Uint8Array(16).fill(1)
    const pages = new Map<string, { committed: CommittedDirectory; page: CatalogPage }>()
    for (const [dirIdText, entries] of entriesByDir) {
      const committed: CommittedDirectory = Object.freeze({
        directoryId: rootId,
        directoryIdText: dirIdText,
        generation: new Uint8Array(16).fill(3),
        generationText: encodeBase64Url(new Uint8Array(16).fill(3)),
        pageCount: 1,
        entryCount: entries.length,
        omittedCount: 0n,
        terminalCommitment: new Uint8Array(32),
      })
      const page: CatalogPage = Object.freeze({
        shareInstance,
        directoryId: rootId,
        directoryIdText: dirIdText,
        generation: committed.generation,
        generationText: committed.generationText,
        pageIndex: 0,
        pageCount: 1,
        terminal: true,
        previousCommitment: new Uint8Array(32),
        entries: Object.freeze([...entries]),
        omittedCount: 0n,
        objectCommitment: new Uint8Array(32),
        encodedBytes: 64,
      })
      pages.set(dirIdText, { committed, page })
    }
    const descriptor: ShareDescriptor = Object.freeze({
      shareInstance,
      shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId,
      syntheticRootId: encodeBase64Url(rootId),
    }) as unknown as ShareDescriptor
    const catalog: CatalogClient = Object.freeze({
      loadDirectory: async (directoryId: Uint8Array) => pages.get(encodeBase64Url(directoryId))!.committed,
      page: async (committed: CommittedDirectory) => pages.get(committed.directoryIdText)!.page,
      browsePage: async (directoryId: Uint8Array) => pages.get(encodeBase64Url(directoryId))!.page,
      peekCachedPages: () => Object.freeze([]),
      scanDirectory: async (directoryId: Uint8Array, onPage: (page: CatalogPage) => 'continue' | 'stop') => {
        onPage(pages.get(encodeBase64Url(directoryId))!.page)
      },
    }) as unknown as CatalogClient
    const revisions: RevisionReader = {
      open: async (fileId: Uint8Array) => {
        const key = encodeBase64Url(fileId)
        const bytes = payloadsById.get(key)!
        const rev = new Uint8Array(16).fill(70)
        return Object.freeze({
          descriptor: Object.freeze({
            shareInstance,
            shareInstanceId: descriptor.shareInstanceId,
            fileId,
            fileIdText: key,
            fileRevision: rev,
            fileRevisionText: encodeBase64Url(rev),
            exactSize: BigInt(bytes.byteLength),
            geometry: new FileGeometry(BigInt(bytes.byteLength), 64n),
          }) as FileRevisionDescriptor,
          leaseId: new Uint8Array(16).fill(99),
          release: async () => undefined,
        })
      },
    }
    const broker: BlockRangeReader = {
      readRange: async function* (revDesc, _leaseId, span) {
        const bytes = payloadsById.get(revDesc.fileIdText)!
        yield Object.freeze({ offset: span.start, data: bytes.subarray(Number(span.start), Number(span.end)) })
      },
    }
    return { descriptor, catalog, revisions, broker }
  }

  function listTreePaths(dir: FakeDirectoryHandle, prefix = ''): string[] {
    const out: string[] = []
    for (const [name, child] of [...dir.children.entries()].sort(([a], [b]) => a.localeCompare(b))) {
      const next = prefix === '' ? name : `${prefix}/${name}`
      if (child instanceof FakeDirectoryHandle) {
        out.push(`${next}/`)
        out.push(...listTreePaths(child, next))
      } else {
        out.push(next)
      }
    }
    return out
  }

  it('writes single-folder, subfolder, multi-file, and multi-root downloads without duplicate top-level folders', async () => {
    const rootId = new Uint8Array(16).fill(2)
    const rootText = encodeBase64Url(rootId)
    const photosId = new Uint8Array(16).fill(10)
    const tripId = new Uint8Array(16).fill(11)
    const docsId = new Uint8Array(16).fill(12)
    const aId = new Uint8Array(16).fill(20)
    const bId = new Uint8Array(16).fill(21)
    const cId = new Uint8Array(16).fill(22)

    const photosEntry: CatalogEntry = Object.freeze({ kind: 'directory', id: photosId, idText: encodeBase64Url(photosId), name: 'Photos' })
    const tripEntry: CatalogEntry = Object.freeze({ kind: 'directory', id: tripId, idText: encodeBase64Url(tripId), name: 'Trip' })
    const docsEntry: CatalogEntry = Object.freeze({ kind: 'directory', id: docsId, idText: encodeBase64Url(docsId), name: 'Docs' })
    const aBytes = new TextEncoder().encode('alpha')
    const bBytes = new TextEncoder().encode('beta')
    const cBytes = new TextEncoder().encode('gamma')
    const fileA: CatalogEntry = Object.freeze({ kind: 'file', id: aId, idText: encodeBase64Url(aId), name: 'a.jpg', expectedSize: BigInt(aBytes.byteLength) })
    const fileB: CatalogEntry = Object.freeze({ kind: 'file', id: bId, idText: encodeBase64Url(bId), name: 'b.jpg', expectedSize: BigInt(bBytes.byteLength) })
    const fileC: CatalogEntry = Object.freeze({ kind: 'file', id: cId, idText: encodeBase64Url(cId), name: 'c.pdf', expectedSize: BigInt(cBytes.byteLength) })
    const payloads = new Map([[fileA.idText, aBytes], [fileB.idText, bBytes], [fileC.idText, cBytes]])

    const runFsaDownload = async (
      taskId: string,
      entriesByDir: ReadonlyMap<string, readonly CatalogEntry[]>,
      policy: SelectionPolicy,
    ) => {
      const fixture = makeCatalogFixture(entriesByDir, payloads, rootId)
      const selection = policy.snapshot()
      const spec = selectionSpecFromPolicy(fixture.descriptor.shareInstanceId, fixture.descriptor.syntheticRootId, selection)
      const key = selectionKey(spec)
      const shape = await inspectSelectionShape(fixture.descriptor, fixture.catalog, selection, new AbortController().signal)
      const offers = planArtifactOffers({ epoch: 1n, selectionKey: key, shape, capabilities: fullCaps })
      if (offers.kind !== 'ready') throw new Error('expected ready offers')
      const store = new MemoryReceiveStore()
      const parent = new FakeDirectoryHandle('Downloads', store.events)
      const session = await openNewFSASession({
        task: {
          taskId,
          selection: spec,
          selectionKey: key,
          artifact: offers.primary.artifact,
          lifecycle: initialReceiveState(taskId),
        },
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store: store as unknown as ReceiveStore,
      })
      const result = await new TransferJob({
        descriptor: fixture.descriptor,
        catalog: fixture.catalog,
        selection,
        revisions: fixture.revisions,
        broker: fixture.broker,
        output: session.transferOutput,
        rootPath: artifactRootPath(offers.primary.artifact),
      }).run()
      assert(result.status === 'completed')
      await session.settle(result)
      await session.close()
      return listTreePaths(parent)
    }

    // 1. Whole single folder Photos/ -> Downloads/Photos/a.jpg and Downloads/Photos/Trip/b.jpg (no Photos/Photos).
    const singleFolderTree = new Map<string, readonly CatalogEntry[]>([
      [rootText, [photosEntry]],
      [photosEntry.idText, [fileA, tripEntry]],
      [tripEntry.idText, [fileB]],
    ])
    expect(await runFsaDownload('t-single-dir', singleFolderTree, new SelectionPolicy(true))).toEqual([
      'Photos/',
      'Photos/a.jpg',
      'Photos/Trip/',
      'Photos/Trip/b.jpg',
    ])

    // 2. Subfolder Photos/Trip/ only -> Downloads/Trip/b.jpg (no Trip/Photos/Trip).
    const tripOnly = new SelectionPolicy(false)
    tripOnly.set(tripEntry, [rootText, photosEntry.idText], true)
    expect(await runFsaDownload('t-subfolder', singleFolderTree, tripOnly)).toEqual([
      'Trip/',
      'Trip/b.jpg',
    ])

    // 3. Multiple root files a.jpg + b.jpg -> Downloads/windshare-download/{a.jpg, b.jpg} (no a.jpg/ folder).
    const multiFileTree = new Map<string, readonly CatalogEntry[]>([
      [rootText, [fileA, fileB]],
    ])
    expect(await runFsaDownload('t-multi-file', multiFileTree, new SelectionPolicy(true))).toEqual([
      'windshare-download/',
      'windshare-download/a.jpg',
      'windshare-download/b.jpg',
    ])

    // 4. Multiple root directories Photos/ + Docs/ -> Downloads/windshare-download/{Docs/c.pdf, Photos/a.jpg}.
    const multiDirTree = new Map<string, readonly CatalogEntry[]>([
      [rootText, [photosEntry, docsEntry]],
      [photosEntry.idText, [fileA]],
      [docsEntry.idText, [fileC]],
    ])
    expect(await runFsaDownload('t-multi-dir', multiDirTree, new SelectionPolicy(true))).toEqual([
      'windshare-download/',
      'windshare-download/Docs/',
      'windshare-download/Docs/c.pdf',
      'windshare-download/Photos/',
      'windshare-download/Photos/a.jpg',
    ])
  })
})

describe('FSA resume completion skip', () => {
  it('skips remote revision opens for intact completed files on FSA resume and preserves externally truncated files', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const shareInstance = new Uint8Array(16).fill(3)
    const rootId = new Uint8Array(16).fill(4)
    const idA = new Uint8Array(16).fill(11)
    const idB = new Uint8Array(16).fill(12)
    const idC = new Uint8Array(16).fill(13)
    const idAText = encodeBase64Url(idA)
    const idBText = encodeBase64Url(idB)
    const idCText = encodeBase64Url(idC)
    const payloadA = new Uint8Array([1, 2, 3, 4])
    const payloadB = new Uint8Array([5, 6, 7, 8, 9])
    const payloadC = new Uint8Array([10, 11, 12, 13, 14, 15])

    const initial = await openNewFSASession({
      task: {
        taskId: 'fsa-resume-skip',
        selection: { shareInstance: encodeBase64Url(shareInstance), syntheticRoot: encodeBase64Url(rootId), defaultSelected: true, rules: [] },
        selectionKey: 'sel-resume-skip',
        artifact: { kind: 'directory-tree', name: 'Docs' },
        lifecycle: initialReceiveState('fsa-resume-skip'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    for (const [fileId, name, data] of [[idAText, 'a.bin', payloadA], [idBText, 'b.bin', payloadB]] as const) {
      const writer = await initial.transferOutput.openFile({
        fileId, path: [name], sourcePath: ['Docs', name], revision: `rev-${name}`, exactSize: BigInt(data.byteLength),
      }, new AbortController().signal)
      await writer.writeAt(0n, data)
      await writer.commit([byteRange(0n, BigInt(data.byteLength))])
    }
    const pausedTask = await initial.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 2n, completedBytes: 9n, discoveredFiles: 3n, discoveredBytes: 15n,
      discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await initial.close()

    const entries: CatalogEntry[] = [
      Object.freeze({ kind: 'file', id: idA, idText: idAText, name: 'a.bin', expectedSize: BigInt(payloadA.byteLength) }),
      Object.freeze({ kind: 'file', id: idB, idText: idBText, name: 'b.bin', expectedSize: BigInt(payloadB.byteLength) }),
      Object.freeze({ kind: 'file', id: idC, idText: idCText, name: 'c.bin', expectedSize: BigInt(payloadC.byteLength) }),
    ]
    const committed: CommittedDirectory = Object.freeze({
      directoryId: rootId, directoryIdText: encodeBase64Url(rootId),
      generation: new Uint8Array(16).fill(5), generationText: encodeBase64Url(new Uint8Array(16).fill(5)),
      pageCount: 1, entryCount: 3, omittedCount: 0n, terminalCommitment: new Uint8Array(32),
    })
    const page: CatalogPage = Object.freeze({
      shareInstance, directoryId: rootId, directoryIdText: committed.directoryIdText,
      generation: committed.generation, generationText: committed.generationText,
      pageIndex: 0, pageCount: 1, terminal: true, previousCommitment: new Uint8Array(32),
      entries: Object.freeze(entries), omittedCount: 0n, objectCommitment: new Uint8Array(32), encodedBytes: 64,
    })
    const descriptor = Object.freeze({
      shareInstance, shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId, syntheticRootId: committed.directoryIdText,
    }) as unknown as ShareDescriptor
    const catalog = Object.freeze({ loadDirectory: async () => committed, page: async () => page }) as unknown as CatalogClient

    const payloads = new Map<string, Uint8Array<ArrayBuffer>>([
      [idBText, payloadB],
      [idCText, payloadC],
    ])
    const openedRevisions: string[] = []
    const revisions: RevisionReader = {
      open: async fileId => {
        const key = encodeBase64Url(fileId)
        openedRevisions.push(key)
        const data = payloads.get(key)
        if (data === undefined) throw new Error('source file deleted on sender')
        const rev = new Uint8Array(16).fill(77)
        const desc: FileRevisionDescriptor = Object.freeze({
          shareInstance, shareInstanceId: descriptor.shareInstanceId,
          fileId: new Uint8Array(fileId), fileIdText: key,
          fileRevision: rev, fileRevisionText: encodeBase64Url(rev),
          exactSize: BigInt(data.byteLength), geometry: new FileGeometry(BigInt(data.byteLength), 16n),
        })
        return Object.freeze({ descriptor: desc, leaseId: new Uint8Array(16).fill(9), release: async () => undefined })
      },
    }
    const broker: BlockRangeReader = {
      readRange: async function* (desc, _leaseId, span) {
        const data = payloads.get(desc.fileIdText)!
        yield Object.freeze({ offset: span.start, data: data.subarray(Number(span.start), Number(span.end)) })
      },
    }

    // Resume 1: a.bin is missing on sender, b.bin is intact locally, only c.bin needs remote open.
    const reopened = await reopenFSASession({
      task: pausedTask, store: store as unknown as ReceiveStore, allowPermissionPrompt: true,
    })
    const resumedResult = await new TransferJob({
      descriptor, catalog, selection: new SelectionPolicy(true).snapshot(),
      revisions, broker, output: reopened.transferOutput,
    }).run()
    await reopened.close()

    expect(resumedResult.status).toBe('completed')
    expect(resumedResult.completedFiles).toBe(3n)
    expect(openedRevisions).toEqual([idCText])

    // An externally truncated file belongs to the user. Resume reports the conflict and preserves the edit.
    const docsDir = parent.children.get('Docs') as FakeDirectoryHandle
    const physicalB = docsDir.children.get('b.bin') as FakeFileHandle
    physicalB.overwriteExternally(new Uint8Array(2))
    openedRevisions.length = 0

    const reopenedAfterEdit = await reopenFSASession({
      task: pausedTask, store: store as unknown as ReceiveStore, allowPermissionPrompt: true,
    })
    const conflict = await new TransferJob({
      descriptor, catalog, selection: new SelectionPolicy(true).snapshot(),
      revisions, broker, output: reopenedAfterEdit.transferOutput,
    }).run()
    await reopenedAfterEdit.close()

    expect(conflict.status).toBe('partial')
    expect(conflict.error).toMatchObject({ fault: { code: 'target-collision' } })
    expect(openedRevisions).toEqual([])
    expect([...physicalB.bytes]).toEqual([0, 0])
  })

  it('commits written FSA bytes and settles to paused(interrupted) on transport stall, then resumes cleanly', async () => {
    const events: string[] = []
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', events)
    const shareInstance = new Uint8Array(16).fill(41)
    const rootId = new Uint8Array(16).fill(42)
    const fileId = new Uint8Array(16).fill(43)
    const fileIdText = encodeBase64Url(fileId)
    const payload = new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8, 9, 10])
    const committed: CommittedDirectory = Object.freeze({
      directoryId: rootId, directoryIdText: encodeBase64Url(rootId),
      generation: new Uint8Array(16).fill(44), generationText: encodeBase64Url(new Uint8Array(16).fill(44)),
      pageCount: 1, entryCount: 1, omittedCount: 0n, terminalCommitment: new Uint8Array(32),
    })
    const page: CatalogPage = Object.freeze({
      shareInstance, directoryId: rootId, directoryIdText: committed.directoryIdText,
      generation: committed.generation, generationText: committed.generationText,
      pageIndex: 0, pageCount: 1, terminal: true, previousCommitment: new Uint8Array(32),
      entries: Object.freeze([Object.freeze({ kind: 'file', id: fileId, idText: fileIdText, name: 'film.mkv', expectedSize: 10n })]),
      omittedCount: 0n, objectCommitment: new Uint8Array(32), encodedBytes: 32,
    })
    const descriptor = Object.freeze({
      shareInstance, shareInstanceId: encodeBase64Url(shareInstance),
      syntheticRoot: rootId, syntheticRootId: committed.directoryIdText,
    }) as unknown as ShareDescriptor
    const catalog = Object.freeze({ loadDirectory: async () => committed, page: async () => page }) as unknown as CatalogClient
    const rev = new Uint8Array(16).fill(45)
    const fileDesc: FileRevisionDescriptor = Object.freeze({
      shareInstance, shareInstanceId: descriptor.shareInstanceId,
      fileId, fileIdText, fileRevision: rev, fileRevisionText: encodeBase64Url(rev),
      exactSize: 10n, geometry: new FileGeometry(10n, 16n),
    })
    const revisions: RevisionReader = {
      open: async () => Object.freeze({ descriptor: fileDesc, leaseId: new Uint8Array(16).fill(46), release: async () => undefined }),
    }
    const readStarts: bigint[] = []
    let interrupted = false
    const broker: BlockRangeReader = {
      readRange: async function* (_desc, _leaseId, span) {
        readStarts.push(span.start)
        if (!interrupted) {
          interrupted = true
          yield Object.freeze({ offset: 0n, data: payload.subarray(0, 6) })
          throw new BlockLaneAttemptsError([
            new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 1, laneEpoch: 0 } }),
          ])
        }
        yield Object.freeze({ offset: span.start, data: payload.subarray(Number(span.start), Number(span.end)) })
      },
    }

    const first = await openNewFSASession({
      task: {
        taskId: 'fsa-interrupted-resume',
        selection: { shareInstance: descriptor.shareInstanceId, syntheticRoot: committed.directoryIdText, defaultSelected: true, rules: [] },
        selectionKey: 'sel-fsa-interrupted',
        artifact: { kind: 'original-file', name: 'film.mkv', singleFileId: fileIdText, singleFilePath: ['film.mkv'], singleFileSize: 10n },
        lifecycle: initialReceiveState('fsa-interrupted-resume'),
      },
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const firstResult = await new TransferJob({
      descriptor, catalog, selection: new SelectionPolicy(true).snapshot(),
      revisions, broker, output: first.transferOutput,
    }).run()
    assert(firstResult.status !== 'detached')
    const pausedRecord = await first.settle(firstResult)
    await first.close()

    expect(firstResult.status).toBe('paused')
    expect(firstResult.pauseReason).toBe('interrupted')
    expect(pausedRecord.lifecycle).toMatchObject({ kind: 'paused', reason: 'interrupted', retainedBytes: 6n })
    const physical = parent.children.get('film.mkv') as FakeFileHandle
    expect([...physical.bytes]).toEqual([1, 2, 3, 4, 5, 6])

    const reopened = await reopenFSASession({
      task: pausedRecord, store: store as unknown as ReceiveStore, allowPermissionPrompt: true,
    })
    const resumedResult = await new TransferJob({
      descriptor, catalog, selection: new SelectionPolicy(true).snapshot(),
      revisions, broker, output: reopened.transferOutput,
    }).run()
    assert(resumedResult.status !== 'detached')
    const completedRecord = await reopened.settle(resumedResult)
    await reopened.close()

    expect(resumedResult.status).toBe('completed')
    expect(completedRecord.lifecycle.kind).toBe('saved')
    expect(readStarts).toEqual([0n, 6n])
    expect([...physical.bytes]).toEqual([...payload])
  })
})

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

describe('FSA root target reservation', () => {
  const singleTask = (taskId: string, name = 'report.bin') => ({
    taskId,
    selection: { shareInstance: `share-${taskId}`, syntheticRoot: 'root', defaultSelected: true, rules: [] },
    selectionKey: `sel-${taskId}`,
    artifact: { kind: 'directory-tree' as const, name, singleFileId: `file-${taskId}` },
    lifecycle: initialReceiveState(taskId),
  })

  it('serializes concurrent single-file and folder reservations targeting the same directory', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)
    const locks = makeBlockingLockManager()

    const [sessionA, sessionB] = await Promise.all([
      openNewFSASession({
        task: singleTask('task-a'),
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store: store as unknown as ReceiveStore,
        locks,
      }),
      openNewFSASession({
        task: singleTask('task-b'),
        parentHandle: parent as unknown as FileSystemDirectoryHandle,
        store: store as unknown as ReceiveStore,
        locks,
      }),
    ])

    const payloadA = new TextEncoder().encode('first-report')
    const payloadB = new TextEncoder().encode('second-report-content')
    const [fileA, fileB] = await Promise.all([
      sessionA.transferOutput.openFile({
        fileId: 'file-task-a', path: ['report.bin'], sourcePath: ['report.bin'], revision: 'rev-a', exactSize: BigInt(payloadA.byteLength),
      }, new AbortController().signal),
      sessionB.transferOutput.openFile({
        fileId: 'file-task-b', path: ['report.bin'], sourcePath: ['report.bin'], revision: 'rev-b', exactSize: BigInt(payloadB.byteLength),
      }, new AbortController().signal),
    ])
    await Promise.all([
      fileA.writeAt(0n, payloadA).then(() => fileA.commit([byteRange(0n, BigInt(payloadA.byteLength))])),
      fileB.writeAt(0n, payloadB).then(() => fileB.commit([byteRange(0n, BigInt(payloadB.byteLength))])),
    ])

    const [settledA, settledB] = await Promise.all([
      sessionA.settle({
        status: 'completed', completedFiles: 1n, completedBytes: BigInt(payloadA.byteLength),
        discoveredFiles: 1n, discoveredBytes: BigInt(payloadA.byteLength), discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
      }),
      sessionB.settle({
        status: 'completed', completedFiles: 1n, completedBytes: BigInt(payloadB.byteLength),
        discoveredFiles: 1n, discoveredBytes: BigInt(payloadB.byteLength), discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
      }),
    ])
    await Promise.all([sessionA.close(), sessionB.close()])

    expect(settledA.lifecycle.kind).toBe('saved')
    expect(settledB.lifecycle.kind).toBe('saved')
    expect(settledA.target.kind === 'fsa' ? settledA.target.reservedName : '').toBe('report.bin')
    expect(settledB.target.kind === 'fsa' ? settledB.target.reservedName : '').toBe('report (1).bin')
    expect(new TextDecoder().decode((parent.children.get('report.bin') as FakeFileHandle).bytes)).toBe('first-report')
    expect(new TextDecoder().decode((parent.children.get('report (1).bin') as FakeFileHandle).bytes)).toBe('second-report-content')

    const folderTask = (taskId: string) => ({
      taskId,
      selection: { shareInstance: `share-${taskId}`, syntheticRoot: 'root', defaultSelected: true, rules: [] },
      selectionKey: `sel-${taskId}`,
      artifact: { kind: 'directory-tree' as const, name: 'Photos' },
      lifecycle: initialReceiveState(taskId),
    })
    const [dirA, dirB] = await Promise.all([
      openNewFSASession({ task: folderTask('dir-a'), parentHandle: parent as unknown as FileSystemDirectoryHandle, store: store as unknown as ReceiveStore }),
      openNewFSASession({ task: folderTask('dir-b'), parentHandle: parent as unknown as FileSystemDirectoryHandle, store: store as unknown as ReceiveStore }),
    ])
    await Promise.all([dirA.close(), dirB.close()])
    expect(parent.children.has('Photos')).toBe(true)
    expect(parent.children.has('Photos (1)')).toBe(true)
  })

  it('recognizes its own single-file placeholder across reopen, rejects external swaps, cleans up on stop/discard, and rolls back failed opens', async () => {
    const store = new MemoryReceiveStore()
    const parent = new FakeDirectoryHandle('Downloads', store.events)

    // 1. Reopen before first checkpoint recognizes the persisted placeholder while protecting the slot from sibling tasks.
    const pausedSession = await openNewFSASession({
      task: singleTask('single-reopen'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    expect(parent.children.has('report.bin')).toBe(true)
    const paused = await pausedSession.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 4n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await pausedSession.close()

    const sibling = await openNewFSASession({
      task: singleTask('single-sibling'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const siblingStopped = await sibling.settle({
      status: 'stopped',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await sibling.close()
    expect(siblingStopped.target.kind === 'fsa' ? siblingStopped.target.reservedName : '').toBe('report (1).bin')
    // Terminal stop removes the untouched reserved placeholder instead of leaking a 0-byte file.
    expect(parent.children.has('report (1).bin')).toBe(false)

    const reopened = await reopenFSASession({
      task: paused, store: store as unknown as ReceiveStore, allowPermissionPrompt: false,
    })
    const writer = await reopened.transferOutput.openFile({
      fileId: 'file-single-reopen', path: ['report.bin'], sourcePath: ['report.bin'], revision: 'rev1', exactSize: 4n,
    }, new AbortController().signal)
    await writer.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await writer.commit([byteRange(0n, 4n)])
    await reopened.close()
    expect([...(parent.children.get('report.bin') as FakeFileHandle).bytes]).toEqual([1, 2, 3, 4])

    // 2. External replacement of the reserved placeholder is detected and preserved.
    const replacedSession = await openNewFSASession({
      task: singleTask('single-swapped', 'invoice.pdf'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const userInvoice = parent.putUserFile('invoice.pdf', new TextEncoder().encode('real-invoice'))
    await expect(replacedSession.transferOutput.openFile({
      fileId: 'file-single-swapped', path: ['invoice.pdf'], sourcePath: ['invoice.pdf'], revision: 'rev1', exactSize: 4n,
    }, new AbortController().signal)).rejects.toMatchObject({ fault: { code: 'target-collision' } })
    expect(userInvoice.writableCalls).toEqual([])
    const swappedPaused = await replacedSession.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 1n, discoveredBytes: 4n, discoveryComplete: true, failedFiles: 0n, failedDirectories: 0n,
    })
    await replacedSession.close()
    await discardFSATask(swappedPaused, store as unknown as ReceiveStore)
    expect(parent.children.get('invoice.pdf')).toBe(userInvoice)

    // 3. Discarding a paused single-file task with no writes removes the untouched 0-byte placeholder.
    const discardableSession = await openNewFSASession({
      task: singleTask('single-discard', 'empty.bin'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: store as unknown as ReceiveStore,
    })
    const discardablePaused = await discardableSession.settle({
      status: 'paused', pauseReason: 'user',
      completedFiles: 0n, completedBytes: 0n, discoveredFiles: 0n, discoveredBytes: 0n, discoveryComplete: false, failedFiles: 0n, failedDirectories: 0n,
    })
    await discardableSession.close()
    expect(parent.children.has('empty.bin')).toBe(true)
    await discardFSATask(discardablePaused, store as unknown as ReceiveStore)
    expect(parent.children.has('empty.bin')).toBe(false)

    // 4. Failed putTask rolls back the newly reserved file placeholder cleanly.
    const failingStore = new MemoryReceiveStore()
    failingStore.putTask = async () => { throw new DOMException('quota', 'QuotaExceededError') }
    await expect(openNewFSASession({
      task: singleTask('single-rollback', 'orphan.bin'),
      parentHandle: parent as unknown as FileSystemDirectoryHandle,
      store: failingStore as unknown as ReceiveStore,
    })).rejects.toMatchObject({ name: 'QuotaExceededError' })
    expect(parent.children.has('orphan.bin')).toBe(false)
  })
})
