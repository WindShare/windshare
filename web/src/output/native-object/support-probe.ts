import { nativeErrorClassForName, type NativeErrorClass } from '../../transfer/native-error'
import type { NativeSupportProbeResult } from './contracts'

export interface ProbeRootDirectoryHandle {
  readonly getDirectoryHandle?: unknown
}

export interface NativeSupportProbeRuntime {
  readonly fileHandlePrototype?: { readonly createSyncAccessHandle?: unknown }
  readonly storage?: { readonly getDirectory?: () => Promise<ProbeRootDirectoryHandle> }
}

/**
 * Verifies Dedicated Worker OPFS availability without mutating browser storage.
 * Checking both `FileSystemFileHandle.prototype.createSyncAccessHandle` and
 * `navigator.storage.getDirectory()` inside the worker catches Private Browsing and
 * ephemeral contexts without creating directories or temporary files on read-only visits.
 */
export async function runNativeSupportProbe(
  runtime: NativeSupportProbeRuntime = defaultProbeRuntime(),
): Promise<NativeSupportProbeResult> {
  if (typeof runtime.fileHandlePrototype?.createSyncAccessHandle !== 'function') {
    return Object.freeze({ supported: false, stage: 'prototype' })
  }
  if (typeof runtime.storage?.getDirectory !== 'function') {
    return Object.freeze({ supported: false, stage: 'storage' })
  }

  try {
    const root = await runtime.storage.getDirectory()
    if (!isProbeRootDirectoryHandle(root)) {
      return Object.freeze({ supported: false, stage: 'root' })
    }
    return Object.freeze({ supported: true })
  } catch (error) {
    return Object.freeze({
      supported: false,
      stage: 'storage',
      errorClass: classifyProbeError(error),
    })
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
  return nativeErrorClassForName((error as { readonly name?: unknown }).name)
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
