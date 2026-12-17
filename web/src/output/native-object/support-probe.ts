import type { NativeErrorClass } from '../../transfer/fault'
import type { NativeSupportProbeResult } from './contracts'

// Self-contained DOMException table keeps the Dedicated Worker probe bundle tiny
// instead of pulling transport/protocol fault classes from `transfer/fault.ts`.
const PROBE_DOM_ERROR_CLASSES: Readonly<Record<string, NativeErrorClass>> = Object.freeze({
  AbortError: 'abort',
  TimeoutError: 'timeout',
  NotAllowedError: 'not_allowed',
  NotFoundError: 'not_found',
  InvalidStateError: 'invalid_state',
  QuotaExceededError: 'quota_exceeded',
  NS_ERROR_DOM_QUOTA_REACHED: 'quota_exceeded',
  DataError: 'data',
  DataCloneError: 'data_clone',
  SecurityError: 'security',
  NotSupportedError: 'not_supported',
  NoModificationAllowedError: 'no_modification_allowed',
  TypeMismatchError: 'type_mismatch',
  OperationError: 'operation',
  InvalidAccessError: 'invalid_access',
  UnknownError: 'dom_unknown',
})

export interface ProbeRootDirectoryHandle {
  readonly getDirectoryHandle?: unknown
}

export interface NativeSupportProbeRuntime {
  readonly fileHandlePrototype?: { readonly createSyncAccessHandle?: unknown }
  readonly storage?: { readonly getDirectory?: () => Promise<ProbeRootDirectoryHandle> }
}

/**
 * Verifies Dedicated Worker OPFS availability without mutating browser storage.
 * Probing `navigator.storage.getDirectory()` inside the worker catches Safari/Firefox
 * Private Browsing and ephemeral contexts without creating directories or temporary
 * files on read-only visits. Runtime `createSyncAccessHandle()` incompatibilities
 * (e.g. pre-Safari-16.4 async handles or broken WebKit backends) are rejected at open
 * time in `worker-runtime.ts` with automatic capability downgrade and portable fallback.
 */
export async function runNativeSupportProbe(
  runtime: NativeSupportProbeRuntime = defaultProbeRuntime(),
): Promise<NativeSupportProbeResult> {
  if (typeof runtime.fileHandlePrototype?.createSyncAccessHandle !== 'function') {
    return Object.freeze({ kind: 'unsupported', stage: 'prototype' })
  }
  if (typeof runtime.storage?.getDirectory !== 'function') {
    return Object.freeze({ kind: 'unsupported', stage: 'storage' })
  }

  try {
    const root = await runtime.storage.getDirectory()
    if (!isProbeRootDirectoryHandle(root)) {
      return Object.freeze({ kind: 'unsupported', stage: 'root' })
    }
    return Object.freeze({ kind: 'supported' })
  } catch (error) {
    const errorClass = classifyProbeError(error)
    if (errorClass === 'quota_exceeded') {
      return Object.freeze({ kind: 'quota-exceeded', stage: 'storage' })
    }
    if (errorClass === 'timeout' || errorClass === 'no_modification_allowed') {
      return Object.freeze({ kind: 'transient', stage: 'storage', errorClass })
    }
    return Object.freeze({ kind: 'unsupported', stage: 'storage', errorClass })
  }
}

function isProbeRootDirectoryHandle(handle: unknown): handle is ProbeRootDirectoryHandle {
  try {
    return typeof handle === 'object' &&
      handle !== null &&
      typeof (handle as ProbeRootDirectoryHandle).getDirectoryHandle === 'function'
  } catch {
    return false
  }
}

function classifyProbeError(error: unknown): NativeErrorClass {
  if (typeof error !== 'object' || error === null || !('name' in error)) return 'unclassified'
  const name = (error as { readonly name?: unknown }).name
  if (typeof name !== 'string') return 'unclassified'
  return PROBE_DOM_ERROR_CLASSES[name] ?? 'unclassified'
}

function defaultProbeRuntime(): NativeSupportProbeRuntime {
  const scope = globalThis as unknown as {
    FileSystemFileHandle?: { prototype?: { createSyncAccessHandle?: unknown } }
    navigator?: { storage?: { getDirectory?: () => Promise<ProbeRootDirectoryHandle> } }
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
  }
}
