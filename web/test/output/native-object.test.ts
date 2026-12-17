import { afterEach, describe, expect, it, vi } from 'vitest'
import { OPFS_TASKS_DIRECTORY, openNewOPFSSession } from '../../src/output/backends/opfs'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { NativeObjectWorkerClient, type NativeWorkerPort } from '../../src/output/native-object/client'
import type {
  NativeReply,
  NativeRequest,
  NativeSupportProbeResult,
  NativeSyncHandle,
} from '../../src/output/native-object/contracts'
import { NativeOutputInitializationError } from '../../src/output/native-object/errors'
import {
  NATIVE_SUPPORT_PROBE_TIMEOUT_MS,
  probeNativeObjectSupport,
  type NativeSupportWorker,
} from '../../src/output/native-object/support'
import { runNativeSupportProbe } from '../../src/output/native-object/support-probe'
import {
  createNativeObjectWorkerHandler,
  type WorkerOPFSDirectoryHandle,
} from '../../src/output/native-object/worker-runtime'
import type { ReceiveStore } from '../../src/output/store/database'
import {
  OutputFaultCode,
  classifyNativeError,
  isQuotaExceededError,
  storagePauseReason,
} from '../../src/transfer/fault'
import { initialReceiveState } from '../../src/transfer/state'
import { createMemoryOPFSEnv, createMockDownloadWindow, MemoryReceiveStore } from './opfs-fixture'

function assertPlainSerializableMessage(value: unknown): void {
  if (
    value === null ||
    typeof value === 'string' ||
    typeof value === 'number' ||
    typeof value === 'boolean' ||
    typeof value === 'bigint' ||
    value instanceof Uint8Array
  ) {
    return
  }
  if (typeof value !== 'object' || Object.getPrototypeOf(value) !== Object.prototype) {
    throw new DOMException('The object can not be cloned.', 'DataCloneError')
  }
  for (const child of Object.values(value)) {
    assertPlainSerializableMessage(child)
  }
}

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
      // Simulate Safari/WebKit rejecting non-plain objects such as FileSystemFileHandle.
      assertPlainSerializableMessage(message)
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

function createSingleHandleStorage(
  createSyncAccessHandle: () => Promise<NativeSyncHandle>,
): { getDirectory: () => Promise<WorkerOPFSDirectoryHandle> } {
  const fileHandle = { createSyncAccessHandle }
  const tasksDir: WorkerOPFSDirectoryHandle = {
    getDirectoryHandle: vi.fn(),
    getFileHandle: async () => fileHandle,
  }
  const rootDir: WorkerOPFSDirectoryHandle = {
    getDirectoryHandle: async () => tasksDir,
    getFileHandle: vi.fn(),
  }
  return { getDirectory: async () => rootDir }
}

function createLegacyAsyncSyncHandle(close: () => Promise<void>): NativeSyncHandle {
  return {
    write: () => 0,
    truncate: () => undefined,
    getSize: (() => Promise.reject(new DOMException('async failure', 'UnknownError'))) as unknown as () => number,
    flush: () => undefined,
    close: close as unknown as () => void,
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
    const { port } = createConnectedWorkerPort(createSingleHandleStorage(async () => {
      throw new DOMException('invalid platform file handle', 'UnknownError')
    }))

    const client = new NativeObjectWorkerClient(port)
    const caught = await client
      .open({ directoryName: OPFS_TASKS_DIRECTORY, objectName: 'task-2.part' })
      .catch((error: unknown) => error)

    expect(caught).toBeInstanceOf(DOMException)
    expect((caught as DOMException).name).toBe('UnknownError')
    const initError = new NativeOutputInitializationError(caught)
    expect(initError.fault.code).toBe(OutputFaultCode.StorageUnavailable)
    expect(classifyNativeError(initError)).toBe('dom_unknown')
  })

  it('rejects legacy asynchronous SyncAccessHandle instances at open time and closes them cleanly', async () => {
    const close = vi.fn(async () => undefined)
    const { port } = createConnectedWorkerPort(
      createSingleHandleStorage(async () => createLegacyAsyncSyncHandle(close)),
    )

    const client = new NativeObjectWorkerClient(port)
    const caught = await client
      .open({ directoryName: OPFS_TASKS_DIRECTORY, objectName: 'task-async.part' })
      .catch((error: unknown) => error)

    expect(caught).toBeInstanceOf(DOMException)
    expect((caught as DOMException).name).toBe('NotSupportedError')
    expect(close).toHaveBeenCalledTimes(1)
  })

  it('closes the SyncAccessHandle when synchronous getSize() throws during open', async () => {
    const close = vi.fn()
    const brokenHandle: NativeSyncHandle = {
      write: () => 0,
      truncate: () => undefined,
      getSize: () => { throw new DOMException('handle closed', 'InvalidStateError') },
      flush: () => undefined,
      close,
    }
    const { port } = createConnectedWorkerPort(createSingleHandleStorage(async () => brokenHandle))

    const client = new NativeObjectWorkerClient(port)
    const caught = await client
      .open({ directoryName: OPFS_TASKS_DIRECTORY, objectName: 'task-broken-size.part' })
      .catch((error: unknown) => error)

    expect(caught).toBeInstanceOf(DOMException)
    expect((caught as DOMException).name).toBe('InvalidStateError')
    expect(close).toHaveBeenCalledTimes(1)
  })
})

describe('runNativeSupportProbe', () => {
  const validPrototype = { createSyncAccessHandle: () => undefined }

  it('verifies Dedicated Worker OPFS root access without creating any directory or file', async () => {
    const getDirectoryHandle = vi.fn()
    const getDirectory = vi.fn(async () => ({ getDirectoryHandle }))

    const result = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage: { getDirectory },
    })

    expect(result).toEqual({ supported: true })
    expect(getDirectory).toHaveBeenCalledTimes(1)
    expect(getDirectoryHandle).not.toHaveBeenCalled()
  })

  it('reports unsupported without touching storage when prototype or storage API is absent', async () => {
    const getDirectory = vi.fn()
    expect(await runNativeSupportProbe({ storage: { getDirectory } })).toEqual({
      supported: false,
      stage: 'prototype',
    })
    expect(await runNativeSupportProbe({ fileHandlePrototype: validPrototype, storage: {} })).toEqual({
      supported: false,
      stage: 'storage',
    })
    expect(getDirectory).not.toHaveBeenCalled()
  })

  it.each([
    ['null', null],
    ['undefined', undefined],
    ['an object missing getDirectoryHandle', {}],
  ])('reports unsupported at root stage when getDirectory() resolves to %s', async (_label, handle) => {
    const result = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage: { getDirectory: async () => handle as never },
    })

    expect(result).toEqual({ supported: false, stage: 'root' })
  })

  it.each([
    ['UnknownError', 'dom_unknown'],
    ['SecurityError', 'security'],
    ['NotSupportedError', 'not_supported'],
    ['QuotaExceededError', 'quota_exceeded'],
    ['NS_ERROR_DOM_QUOTA_REACHED', 'quota_exceeded'],
  ] as const)('classifies getDirectory() %s rejections with errorClass %s', async (name, errorClass) => {
    const result = await runNativeSupportProbe({
      fileHandlePrototype: validPrototype,
      storage: {
        getDirectory: async () => { throw new DOMException('blocked', name) },
      },
    })

    expect(result).toEqual({ supported: false, stage: 'storage', errorClass })
  })
})

describe('probeNativeObjectSupport', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  function createDeferredWorker() {
    const workers: Array<NativeSupportWorker & { terminated: boolean }> = []
    const Worker = class implements NativeSupportWorker {
      onmessage: ((event: MessageEvent<unknown>) => void) | null = null
      onerror: ((event: ErrorEvent) => void) | null = null
      onmessageerror: ((event: MessageEvent<unknown>) => void) | null = null
      terminated = false
      constructor() { workers.push(this) }
      terminate(): void { this.terminated = true }
    } as unknown as NonNullable<Parameters<typeof probeNativeObjectSupport>[0]['Worker']>
    return { Worker, workers }
  }

  it('reports worker timeouts with errorClass timeout and terminates the worker', async () => {
    vi.useFakeTimers()
    const { Worker, workers } = createDeferredWorker()
    const pending = probeNativeObjectSupport({ Worker })

    await vi.advanceTimersByTimeAsync(NATIVE_SUPPORT_PROBE_TIMEOUT_MS)
    const result = await pending

    expect(result).toEqual({ supported: false, stage: 'worker', errorClass: 'timeout' })
    expect(workers[0]!.terminated).toBe(true)
  })

  it('normalizes structured worker replies and rejects malformed payloads safely', async () => {
    const { Worker, workers } = createDeferredWorker()
    const expected: NativeSupportProbeResult = { supported: false, stage: 'storage', errorClass: 'security' }
    const p1 = probeNativeObjectSupport({ Worker })
    workers[0]!.onmessage?.({ data: expected } as MessageEvent<unknown>)
    expect(await p1).toEqual(expected)

    const p2 = probeNativeObjectSupport({ Worker })
    workers[1]!.onmessage?.({ data: 'corrupted' } as MessageEvent<unknown>)
    expect(await p2).toEqual({ supported: false, stage: 'worker', errorClass: 'unclassified' })

    const p3 = probeNativeObjectSupport({ Worker })
    workers[2]!.onerror?.({ error: new DOMException('blocked by CSP', 'SecurityError') } as ErrorEvent)
    expect(await p3).toEqual({ supported: false, stage: 'worker', errorClass: 'security' })

    const p4 = probeNativeObjectSupport({ Worker })
    workers[3]!.onerror?.({} as ErrorEvent)
    expect(await p4).toEqual({ supported: false, stage: 'worker', errorClass: 'unclassified' })
  })
})

describe('classifyNativeError, quota fault preservation, and OPFS reservation diagnostics', () => {
  it('classifies WebKit and storage DOMExceptions unambiguously', () => {
    expect(classifyNativeError(new DOMException('cannot clone', 'DataCloneError'))).toBe('data_clone')
    expect(classifyNativeError(new DOMException('transient', 'UnknownError'))).toBe('dom_unknown')
    expect(classifyNativeError(new DOMException('write failed', 'OperationError'))).toBe('operation')
    expect(classifyNativeError(new DOMException('bad access', 'InvalidAccessError'))).toBe('invalid_access')
    expect(classifyNativeError(new DOMException('full', 'NS_ERROR_DOM_QUOTA_REACHED'))).toBe('quota_exceeded')
    expect(classifyNativeError(new Error('generic failure'))).toBe('unclassified')
    expect(classifyNativeError(new NativeOutputInitializationError(new DOMException('cannot clone', 'DataCloneError')))).toBe('data_clone')
  })

  it.each([
    'QuotaExceededError',
    'NS_ERROR_DOM_QUOTA_REACHED',
  ] as const)('preserves QuotaExceeded fault semantics when NativeOutputInitializationError wraps %s', name => {
    const error = new NativeOutputInitializationError(new DOMException('origin full', name))
    expect(error.fault.code).toBe(OutputFaultCode.QuotaExceeded)
    expect(error.message).toBe('Browser storage is full')
    expect(isQuotaExceededError(error)).toBe(true)
    expect(storagePauseReason(error)).toBe('storage-full')
    expect(classifyNativeError(error)).toBe('quota_exceeded')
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
        error_class: 'dom_unknown',
      },
    })
  })
})
