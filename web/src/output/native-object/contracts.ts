import type { NativeErrorClass } from '../../transfer/fault'

/**
 * Plain serializable OPFS file location passed to the Dedicated Worker so the worker
 * acquires its own `FileSystemFileHandle` instead of structured-cloning handles across
 * `postMessage` (which Safari/WebKit rejects with `DataCloneError`).
 */
export interface NativeObjectTarget {
  readonly directoryName: string
  readonly objectName: string
}

export type NativeSupportProbeStage =
  | 'worker'
  | 'prototype'
  | 'storage'
  | 'root'

export type NativeSupportProbeResult =
  | Readonly<{ kind: 'supported' }>
  | Readonly<{ kind: 'quota-exceeded'; stage: NativeSupportProbeStage }>
  | Readonly<{ kind: 'unsupported'; stage: NativeSupportProbeStage; errorClass?: NativeErrorClass }>
  | Readonly<{ kind: 'transient'; stage: NativeSupportProbeStage; errorClass: NativeErrorClass }>

/** The worker resolves a write only after every byte has reached the native handle. */
export interface NativeObjectIO {
  writeAt(offset: bigint, bytes: Uint8Array): Promise<void>
  truncate(length: bigint): Promise<void>
  size(): Promise<bigint>
  flush(): Promise<void>
  close(): Promise<void>
}

export type NativeObjectFactory = (target: NativeObjectTarget) => Promise<NativeObjectIO>

export interface NativeSyncHandle {
  write(bytes: Uint8Array, options: { at: number }): number
  truncate(length: number): void
  getSize(): number
  flush(): void
  close(): void
}

export type NativeRequest = Readonly<{ id: number } & (
  | { kind: 'open'; directoryName: string; objectName: string }
  | { kind: 'write'; offset: bigint; bytes: Uint8Array }
  | { kind: 'truncate'; length: bigint }
  | { kind: 'size' | 'flush' | 'close' }
)>
export type NativeReply = Readonly<{ id: number } & (
  | { ok: true; size?: bigint }
  | { ok: false; name: string; message: string }
)>
