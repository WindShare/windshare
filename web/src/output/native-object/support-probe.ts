import { OPFS_TASKS_DIRECTORY } from './contracts'

const OPFS_PROBE_FILE_PREFIX = '.windshare-probe-'
const PROBE_RANDOM_BYTES = 16
const QUOTA_ERROR_NAMES = new Set(['QuotaExceededError', 'NS_ERROR_DOM_QUOTA_REACHED'])

let fallbackProbeSequence = 0

export interface ProbeSyncAccessHandle {
  getSize(): unknown
  close(): unknown
}

export interface ProbeSyncFileHandle {
  createSyncAccessHandle?: () => Promise<ProbeSyncAccessHandle>
}

export interface ProbeDirectoryHandle {
  getDirectoryHandle(name: string, options?: { create?: boolean }): Promise<ProbeDirectoryHandle>
  getFileHandle(name: string, options?: { create?: boolean }): Promise<ProbeSyncFileHandle>
  removeEntry(name: string): Promise<void>
}

export interface NativeSupportProbeRuntime {
  readonly fileHandlePrototype?: { readonly createSyncAccessHandle?: unknown }
  readonly storage?: { readonly getDirectory?: () => Promise<ProbeDirectoryHandle> }
  readonly createProbeId?: () => string
}

/**
 * Verifies OPFS `SyncAccessHandle` usability inside the Dedicated Worker context.
 * Prototype inspection alone yields false positives on Safari/WebKit runtimes where
 * `createSyncAccessHandle` exists on `FileSystemFileHandle.prototype` yet rejects at
 * runtime (e.g. WebKit Bug #251460 or builds without a sync backend) or returns
 * pre-Safari-16.4 Promises from synchronous access handle methods.
 */
export async function runNativeSupportProbe(
  runtime: NativeSupportProbeRuntime = defaultProbeRuntime(),
): Promise<boolean> {
  if (typeof runtime.fileHandlePrototype?.createSyncAccessHandle !== 'function') return false
  if (typeof runtime.storage?.getDirectory !== 'function') return false

  let directory: ProbeDirectoryHandle | undefined
  let probeFileName: string | undefined
  let syncHandle: ProbeSyncAccessHandle | undefined
  try {
    const root = await runtime.storage.getDirectory()
    if (typeof root?.getDirectoryHandle !== 'function') return false
    directory = await root.getDirectoryHandle(OPFS_TASKS_DIRECTORY, { create: true })
    const candidateName = `${OPFS_PROBE_FILE_PREFIX}${(runtime.createProbeId ?? defaultProbeId)()}`
    const file = await directory.getFileHandle(candidateName, { create: true })
    probeFileName = candidateName
    if (typeof file?.createSyncAccessHandle !== 'function') return false
    syncHandle = await file.createSyncAccessHandle()
    return isSynchronousSizeResult(syncHandle.getSize())
  } catch (error) {
    // Preserve `storage-full` diagnostics when OPFS itself is supported but origin quota is exhausted.
    return isQuotaExceededProbeError(error)
  } finally {
    await cleanupProbeResources(syncHandle, directory, probeFileName)
  }
}

function isSynchronousSizeResult(value: unknown): boolean {
  if (isThenable(value)) {
    // Drain legacy pre-16.4 Safari Promise returns so rejections never escape unhandled.
    void Promise.resolve(value).catch(() => undefined)
    return false
  }
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

function isThenable(value: unknown): value is PromiseLike<unknown> {
  return (typeof value === 'object' || typeof value === 'function') &&
    value !== null &&
    'then' in value &&
    typeof (value as { then?: unknown }).then === 'function'
}

async function cleanupProbeResources(
  syncHandle: ProbeSyncAccessHandle | undefined,
  directory: ProbeDirectoryHandle | undefined,
  probeFileName: string | undefined,
): Promise<void> {
  if (syncHandle !== undefined) {
    try { await syncHandle.close() } catch { /* Best-effort probe handle release. */ }
  }
  if (directory !== undefined && probeFileName !== undefined) {
    try { await directory.removeEntry(probeFileName) } catch { /* Best-effort probe file cleanup. */ }
  }
}

function isQuotaExceededProbeError(error: unknown): boolean {
  if (typeof error !== 'object' || error === null || !('name' in error)) return false
  return typeof error.name === 'string' && QUOTA_ERROR_NAMES.has(error.name)
}

function defaultProbeId(): string {
  const cryptoApi = (globalThis as unknown as {
    crypto?: {
      randomUUID?: () => string
      getRandomValues?: (buffer: Uint8Array) => Uint8Array
    }
  }).crypto
  if (typeof cryptoApi?.randomUUID === 'function') return cryptoApi.randomUUID()
  if (typeof cryptoApi?.getRandomValues === 'function') {
    const bytes = cryptoApi.getRandomValues(new Uint8Array(PROBE_RANDOM_BYTES))
    return Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('')
  }
  fallbackProbeSequence += 1
  return `${Date.now().toString(36)}-${fallbackProbeSequence.toString(36)}`
}

function defaultProbeRuntime(): NativeSupportProbeRuntime {
  const scope = globalThis as unknown as {
    FileSystemFileHandle?: { prototype?: { createSyncAccessHandle?: unknown } }
    navigator?: { storage?: { getDirectory?: () => Promise<ProbeDirectoryHandle> } }
  }
  const storage = scope.navigator?.storage
  return {
    ...(scope.FileSystemFileHandle?.prototype === undefined
      ? {}
      : { fileHandlePrototype: scope.FileSystemFileHandle.prototype }),
    ...(storage === undefined ? {} : {
      storage: {
        ...(typeof storage.getDirectory === 'function'
          ? { getDirectory: () => storage.getDirectory!() }
          : {}),
      },
    }),
    createProbeId: defaultProbeId,
  }
}
