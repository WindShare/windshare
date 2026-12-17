import { describe, expect, it, vi } from 'vitest'
import { openNewOPFSSession } from '../../src/output/backends/opfs'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { NativeObjectWorkerClient, type NativeWorkerPort } from '../../src/output/native-object/client'
import {
  OPFS_TASKS_DIRECTORY,
  type NativeReply,
  type NativeRequest,
  type NativeSyncHandle,
} from '../../src/output/native-object/contracts'
import { NativeOutputInitializationError } from '../../src/output/native-object/errors'
import {
  runNativeSupportProbe,
  type ProbeDirectoryHandle,
  type ProbeSyncAccessHandle,
} from '../../src/output/native-object/support-probe'
import {
  createNativeObjectWorkerHandler,
  type WorkerOPFSDirectoryHandle,
} from '../../src/output/native-object/worker-runtime'
import type { ReceiveStore } from '../../src/output/store/database'
import { classifyNativeError } from '../../src/transfer/fault'
import { initialReceiveState } from '../../src/transfer/state'
import { createMemoryOPFSEnv, createMockDownloadWindow, MemoryReceiveStore } from './opfs-fixture'

function createInMemorySyncHandle(): {
  readonly handle: NativeSyncHandle
  readonly readBytes: () => Uint8Array
  readonly isClosed: () => boolean
} {
  let bytes = new Uint8Array(0)
  let closed = false
  return {
    handle: {
      write(chunk, { at }) {
        const end = at + chunk.byteLength
        if (end > bytes.byteLength) {
          const grown = new Uint8Array(end)
          grown.set(bytes)
          bytes = grown
        }
        bytes.set(chunk, at)
        return chunk.byteLength
      },
      truncate(length) {
        const resized = new Uint8Array(length)
        resized.set(bytes.subarray(0, Math.min(length, bytes.byteLength)))
        bytes = resized
      },
      getSize: () => bytes.byteLength,
      flush: () => undefined,
      close: () => { closed = true },
    },
    readBytes: () => bytes,
    isClosed: () => closed,
  }
}

function createConnectedWorkerPort(
  storage: { getDirectory?: () => Promise<WorkerOPFSDirectoryHandle> },
): {
  readonly port: NativeWorkerPort
  readonly sentMessages: NativeRequest[]
  readonly isTerminated: () => boolean
} {
  const sentMessages: NativeRequest[] = []
  let terminated = false
  const port: NativeWorkerPort = {
    onmessage: null,
    onerror: null,
    onmessageerror: null,
    postMessage(message) {
      // Simulate Safari/WebKit rejecting non-JSON/FileSystemHandle values during structured clone.
      JSON.stringify(message, (_key, value) => (typeof value === 'bigint' ? value.toString() : value))
      sentMessages.push(message)
      void handler(message)
    },
    terminate() {
      terminated = true
    },
  }
  const handler = createNativeObjectWorkerHandler({
    postMessage(reply: NativeReply) {
      if (!terminated) port.onmessage?.({ data: reply } as MessageEvent<NativeReply>)
    },
    storage,
  })
  return { port, sentMessages, isTerminated: () => terminated }
}

function createProbeStorage(options: Readonly<{
  syncHandle?: () => Promise<ProbeSyncAccessHandle>
  getDirectoryError?: unknown
  getDirectoryHandleError?: unknown
  getFileHandleError?: unknown
  removeEntryError?: unknown
}> = {}) {
  const createdFiles: string[] = []
  const removedFiles: string[] = []
  const tasksDir: ProbeDirectoryHandle = {
    getDirectoryHandle: async () => tasksDir,
    getFileHandle: async name => {
      if (options.getFileHandleError !== undefined) throw options.getFileHandleError
      createdFiles.push(name)
      return {
        createSyncAccessHandle: options.syncHandle ?? (async () => ({
          getSize: () => 0,
          close: () => undefined,
        })),
      }
    },
    removeEntry: async name => {
      if (options.removeEntryError !== undefined) throw options.removeEntryError
      removedFiles.push(name)
    },
  }
  const root: ProbeDirectoryHandle = {
    getDirectoryHandle: async name => {
      expect(name).toBe(OPFS_TASKS_DIRECTORY)
      if (options.getDirectoryHandleError !== undefined) throw options.getDirectoryHandleError
      return tasksDir
    },
    getFileHandle: async () => { throw new Error('unexpected root file creation') },
    removeEntry: async () => undefined,
  }
  return {
    storage: {
      getDirectory: async () => {
        if (options.getDirectoryError !== undefined) throw options.getDirectoryError
        return root
      },
    },
    createdFiles,
    removedFiles,
  }
}

describe('native OPFS worker path-based opening', () => {
  it('opens OPFS files inside the worker using plain serializable path segments without cloning handles', async () => {
    const sync = createInMemorySyncHandle()
    const getDirectoryHandle = vi.fn(async (name: string, options?: { create?: boolean }) => {
      expect(name).toBe(OPFS_TASKS_DIRECTORY)
      expect(options).toEqual({ create: true })
      return {
        getDirectoryHandle: vi.fn(),
        getFileHandle: vi.fn(async (fileName: string, fileOptions?: { create?: boolean }) => {
          expect(fileName).toBe('task-1.part')
          expect(fileOptions).toEqual({ create: true })
          return { createSyncAccessHandle: async () => sync.handle }
        }),
      }
    })
    const { port, sentMessages, isTerminated } = createConnectedWorkerPort({
      getDirectory: async () => ({
        getDirectoryHandle,
        getFileHandle: vi.fn(),
      }),
    })

    const client = new NativeObjectWorkerClient(port)
    await client.open({ directoryName: OPFS_TASKS_DIRECTORY, objectName: 'task-1.part' })
    expect(sentMessages[0]).toEqual({
      id: 1,
      kind: 'open',
      directoryName: OPFS_TASKS_DIRECTORY,
      objectName: 'task-1.part',
    })

    await client.writeAt(0n, new Uint8Array([1, 2, 3, 4]))
    await client.flush()
    expect(await client.size()).toBe(4n)
    await client.truncate(2n)
    expect(await client.size()).toBe(2n)
    await client.close()

    expect(sync.readBytes()).toEqual(new Uint8Array([1, 2]))
    expect(sync.isClosed()).toBe(true)
    expect(isTerminated()).toBe(true)
  })

  it('preserves DOMException names from worker open failures across the worker boundary', async () => {
    const { port } = createConnectedWorkerPort({
      getDirectory: async () => ({
        getDirectoryHandle: async () => ({
          getDirectoryHandle: vi.fn(),
          getFileHandle: async () => ({
            createSyncAccessHandle: async () => {
              throw new DOMException('invalid platform file handle', 'UnknownError')
            },
          }),
        }),
        getFileHandle: vi.fn(),
      }),
    })

    const client = new NativeObjectWorkerClient(port)
    const caught = await client
      .open({ directoryName: OPFS_TASKS_DIRECTORY, objectName: 'task-2.part' })
      .catch((error: unknown) => error)

    expect(caught).toBeInstanceOf(DOMException)
    expect((caught as DOMException).name).toBe('UnknownError')
    expect(classifyNativeError(new NativeOutputInitializationError(caught))).toBe('unknown_error')
  })
})

describe('runNativeSupportProbe', () => {
  const validPrototype = { createSyncAccessHandle: () => undefined }

  it('opens a uniquely named probe SyncAccessHandle, verifies synchronous getSize(), and cleans up', async () => {
    const closed = vi.fn()
    const { storage, createdFiles, removedFiles } = createProbeStorage({
      syncHandle: async () => ({
        getSize: () => 0,
        close: closed,
      }),
    })

    const supported = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage,
      createProbeId: () => 'probe-id-1',
    })

    expect(supported).toBe(true)
    expect(createdFiles).toEqual(['.windshare-probe-probe-id-1'])
    expect(closed).toHaveBeenCalledTimes(1)
    expect(removedFiles).toEqual(['.windshare-probe-probe-id-1'])
  })

  it('rejects runtimes where createSyncAccessHandle throws NotSupportedError or UnknownError and still removes the probe file', async () => {
    for (const error of [
      new DOMException('Backend does not support this operation', 'NotSupportedError'),
      new DOMException('invalid platform file handle', 'UnknownError'),
    ]) {
      const { storage, createdFiles, removedFiles } = createProbeStorage({
        syncHandle: async () => { throw error },
      })

      const supported = await runNativeSupportProbe({
        fileHandlePrototype: validPrototype,
        storage,
        createProbeId: () => 'probe-fail',
      })

      expect(supported).toBe(false)
      expect(createdFiles).toEqual(['.windshare-probe-probe-fail'])
      expect(removedFiles).toEqual(['.windshare-probe-probe-fail'])
    }
  })

  it('rejects legacy asynchronous SyncAccessHandle implementations whose getSize() returns a Promise', async () => {
    const close = vi.fn(async () => undefined)
    const { storage, removedFiles } = createProbeStorage({
      syncHandle: async () => ({
        getSize: () => Promise.reject(new DOMException('async failure', 'UnknownError')),
        close,
      }),
    })

    const supported = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage,
      createProbeId: () => 'legacy-async',
    })

    expect(supported).toBe(false)
    expect(close).toHaveBeenCalledTimes(1)
    expect(removedFiles).toEqual(['.windshare-probe-legacy-async'])
  })

  it.each([
    new DOMException('Storage quota exceeded', 'QuotaExceededError'),
    new DOMException('Storage quota exceeded', 'NS_ERROR_DOM_QUOTA_REACHED'),
  ])('keeps OPFS enabled when probe creation hits %s so storage-full diagnostics stay accurate', async quotaError => {
    const { storage, removedFiles } = createProbeStorage({
      getFileHandleError: quotaError,
    })

    const supported = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage,
      createProbeId: () => 'quota-full',
    })

    expect(supported).toBe(true)
    expect(removedFiles).toEqual([])
  })

  it('returns false without touching storage when prototype or storage API is absent', async () => {
    const getDirectory = vi.fn()
    expect(await runNativeSupportProbe({ storage: { getDirectory } })).toBe(false)
    expect(await runNativeSupportProbe({ fileHandlePrototype: validPrototype, storage: {} })).toBe(false)
    expect(getDirectory).not.toHaveBeenCalled()
  })
})

describe('classifyNativeError and OPFS reservation diagnostics', () => {
  it('classifies WebKit and storage DOMExceptions beyond the initial subset', () => {
    expect(classifyNativeError(new DOMException('cannot clone', 'DataCloneError'))).toBe('data_clone')
    expect(classifyNativeError(new DOMException('transient', 'UnknownError'))).toBe('unknown_error')
    expect(classifyNativeError(new DOMException('write failed', 'OperationError'))).toBe('operation')
    expect(classifyNativeError(new DOMException('bad access', 'InvalidAccessError'))).toBe('invalid_access')
    expect(classifyNativeError(new DOMException('full', 'NS_ERROR_DOM_QUOTA_REACHED'))).toBe('quota_exceeded')
    expect(classifyNativeError(new NativeOutputInitializationError(new DOMException('cannot clone', 'DataCloneError')))).toBe('data_clone')
  })

  it('records the failing reservation stage and native error class on OPFS output_reservation failures', async () => {
    const { env } = createMemoryOPFSEnv()
    const { windowPort } = createMockDownloadWindow()
    const store = new MemoryReceiveStore() as unknown as ReceiveStore
    const traces: OutputTraceEvent[] = []
    const taskId = 'opfs-stage-trace'
    const initError = new NativeOutputInitializationError(
      new DOMException('invalid platform file handle', 'UnknownError'),
    )

    await expect(openNewOPFSSession({
      task: {
        taskId,
        selection: { shareInstance: 's', syntheticRoot: 'root', defaultSelected: true, rules: [] },
        selectionKey: 'sel',
        artifact: { kind: 'original-file', name: 'photo.jpg', singleFileId: 'f1' },
        lifecycle: initialReceiveState(taskId),
      },
      store,
      windowPort,
      env: {
        ...env,
        openNativeObject: async () => { throw initError },
      },
      diagnostics: {
        backend: 'origin_private',
        trace: { current: event => { traces.push(event) } },
      },
    })).rejects.toBe(initError)

    expect(traces).toContainEqual({
      eventName: 'output_reservation',
      payload: {
        backend: 'origin_private',
        task_id: taskId,
        transition: 'failed',
        stage: 'native_open',
        error_class: 'unknown_error',
      },
    })
  })
})
