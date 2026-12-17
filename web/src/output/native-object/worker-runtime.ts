import type { NativeObjectTarget, NativeReply, NativeRequest, NativeSyncHandle } from './contracts'
import { isSynchronousSizeResult, truncateNativeObject, writeNativeBytes } from './sync-operations'

export interface WorkerSyncFileHandle {
  createSyncAccessHandle?: () => Promise<NativeSyncHandle>
}

export interface WorkerOPFSDirectoryHandle {
  getDirectoryHandle(name: string, options?: { create?: boolean }): Promise<WorkerOPFSDirectoryHandle>
  getFileHandle(name: string, options?: { create?: boolean }): Promise<WorkerSyncFileHandle>
}

export interface WorkerStoragePort {
  getDirectory?: () => Promise<WorkerOPFSDirectoryHandle>
}

export interface NativeObjectWorkerRuntime {
  readonly postMessage: (reply: NativeReply) => void
  readonly storage?: WorkerStoragePort
}

/**
 * Serializes all OPFS `SyncAccessHandle` operations for one Dedicated Worker so
 * concurrent messages cannot interleave writes, flushes, or close cuts.
 */
export function createNativeObjectWorkerHandler(
  runtime: NativeObjectWorkerRuntime,
): (request: NativeRequest) => Promise<void> {
  let handle: NativeSyncHandle | undefined
  let tail: Promise<void> = Promise.resolve()

  const openHandle = async (target: NativeObjectTarget): Promise<NativeSyncHandle> => {
    if (handle !== undefined) throw new Error('Native object is already open')
    const storage = runtime.storage ?? defaultWorkerStorage()
    if (typeof storage?.getDirectory !== 'function') {
      throw new DOMException('Origin Private File System is unavailable', 'NotSupportedError')
    }
    const root = await storage.getDirectory()
    const directory = await root.getDirectoryHandle(target.directoryName, { create: true })
    const file = await directory.getFileHandle(target.objectName, { create: true })
    if (typeof file.createSyncAccessHandle !== 'function') {
      throw new DOMException('Origin Private File System sync access is unavailable', 'NotSupportedError')
    }
    const syncHandle = await file.createSyncAccessHandle()
    try {
      // Pre-Safari-16.4 SyncAccessHandle methods returned Promises instead of numbers;
      // reject asynchronous handles before any writes occur and always release the handle on failure.
      if (!isSynchronousSizeResult(syncHandle.getSize())) {
        throw new DOMException('Origin Private File System sync access is asynchronous', 'NotSupportedError')
      }
    } catch (error) {
      try { await (syncHandle.close as () => unknown)() } catch { /* Best-effort release of failed handle. */ }
      throw error
    }
    return syncHandle
  }

  const execute = async (request: NativeRequest): Promise<bigint | undefined> => {
    if (request.kind === 'open') {
      handle = await openHandle(request)
      return undefined
    }
    if (handle === undefined) throw new Error('Native object is closed')
    switch (request.kind) {
      case 'write':
        writeNativeBytes(handle, request.offset, request.bytes)
        return undefined
      case 'truncate':
        truncateNativeObject(handle, request.length)
        return undefined
      case 'size':
        return BigInt(handle.getSize())
      case 'flush':
        handle.flush()
        return undefined
      case 'close':
        handle.close()
        handle = undefined
        return undefined
    }
  }

  return request => {
    tail = tail.then(async () => {
      try {
        const size = await execute(request)
        runtime.postMessage({ id: request.id, ok: true, ...(size === undefined ? {} : { size }) })
      } catch (error) {
        try { handle?.close() } catch { /* Preserve the primary failure. */ }
        handle = undefined
        runtime.postMessage({ id: request.id, ok: false, ...errorDetails(error) })
      }
    })
    return tail
  }
}

function defaultWorkerStorage(): WorkerStoragePort | undefined {
  const storage = (globalThis as unknown as { navigator?: { storage?: WorkerStoragePort } }).navigator?.storage
  if (storage === undefined) return undefined
  return typeof storage.getDirectory === 'function'
    ? { getDirectory: () => storage.getDirectory!() }
    : {}
}

function errorDetails(error: unknown): { name: string; message: string } {
  if (error instanceof DOMException || error instanceof Error) {
    return { name: error.name, message: error.message }
  }
  return { name: 'Error', message: String(error) }
}
