import { classifyNativeError, type NativeErrorClass } from '../../transfer/fault'
import type { NativeSupportProbeResult, NativeSupportProbeStage } from './contracts'

export const NATIVE_SUPPORT_PROBE_TIMEOUT_MS = 5_000

const VALID_STAGES: ReadonlySet<string> = new Set<NativeSupportProbeStage>([
  'worker',
  'prototype',
  'storage',
  'root',
])

const VALID_ERROR_CLASSES: ReadonlySet<string> = new Set<NativeErrorClass>([
  'abort',
  'timeout',
  'not_allowed',
  'not_found',
  'invalid_state',
  'quota_exceeded',
  'data',
  'data_clone',
  'security',
  'not_supported',
  'no_modification_allowed',
  'type_mismatch',
  'operation',
  'invalid_access',
  'dom_unknown',
  'unclassified',
])

export interface NativeSupportWorker {
  onmessage: ((event: MessageEvent<unknown>) => void) | null
  onerror: ((event: ErrorEvent) => void) | null
  onmessageerror: ((event: MessageEvent<unknown>) => void) | null
  terminate(): void
}

export interface NativeSupportRuntime {
  readonly Worker?: new (url: URL, options: WorkerOptions) => NativeSupportWorker
}

/** Window API presence cannot establish a Dedicated Worker's sync-access capability. */
export function probeNativeObjectSupport(
  runtime: NativeSupportRuntime,
  signal?: AbortSignal,
): Promise<NativeSupportProbeResult> {
  if (signal?.aborted) return Promise.reject(abortReason(signal))
  // Vite recognizes Worker entries by this constructor name and the direct URL expression.
  // Keep the injected constructor under that name so production emits compiled, same-origin JS.
  const Worker = runtime.Worker
  if (Worker === undefined) {
    return Promise.resolve(Object.freeze({ kind: 'unsupported', stage: 'worker' }))
  }
  return new Promise((resolve, reject) => {
    let worker: NativeSupportWorker
    try {
      worker = new Worker(new URL('./support-worker.ts', import.meta.url), { type: 'module' })
    } catch (error) {
      resolve(Object.freeze({ kind: 'unsupported', stage: 'worker', errorClass: classifyNativeError(error) }))
      return
    }
    if (signal?.aborted) {
      worker.terminate()
      reject(abortReason(signal))
      return
    }
    let settled = false
    const onAbort = () => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      worker.terminate()
      reject(abortReason(signal))
    }
    const finish = (result: NativeSupportProbeResult) => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      signal?.removeEventListener('abort', onAbort)
      worker.terminate()
      resolve(result)
    }
    const timer = setTimeout(
      () => finish(Object.freeze({ kind: 'transient', stage: 'worker', errorClass: 'timeout' })),
      NATIVE_SUPPORT_PROBE_TIMEOUT_MS,
    )
    signal?.addEventListener('abort', onAbort, { once: true })
    worker.onmessage = event => finish(parseProbeResult(event.data))
    worker.onerror = () => finish(Object.freeze({ kind: 'unsupported', stage: 'worker', errorClass: 'unclassified' }))
    worker.onmessageerror = () => finish(Object.freeze({ kind: 'unsupported', stage: 'worker', errorClass: 'unclassified' }))
  })
}

function parseProbeResult(data: unknown): NativeSupportProbeResult {
  if (typeof data !== 'object' || data === null) {
    return Object.freeze({ kind: 'unsupported', stage: 'worker', errorClass: 'unclassified' })
  }
  const record = data as Partial<{
    readonly kind: unknown
    readonly stage: unknown
    readonly errorClass: unknown
  }>
  if (record.kind === 'supported') {
    return Object.freeze({ kind: 'supported' })
  }
  const stage: NativeSupportProbeStage =
    typeof record.stage === 'string' && VALID_STAGES.has(record.stage)
      ? record.stage as NativeSupportProbeStage
      : 'worker'
  if (record.kind === 'quota-exceeded') {
    return Object.freeze({ kind: 'quota-exceeded', stage })
  }
  const errorClass =
    typeof record.errorClass === 'string' && VALID_ERROR_CLASSES.has(record.errorClass)
      ? record.errorClass as NativeErrorClass
      : undefined
  if (record.kind === 'transient') {
    return Object.freeze({ kind: 'transient', stage, errorClass: errorClass ?? 'unclassified' })
  }
  if (record.kind === 'unsupported') {
    return Object.freeze({
      kind: 'unsupported',
      stage,
      ...(errorClass === undefined ? {} : { errorClass }),
    })
  }
  return Object.freeze({ kind: 'unsupported', stage: 'worker', errorClass: 'unclassified' })
}

function abortReason(signal: AbortSignal | undefined): unknown {
  return signal?.reason ?? new DOMException('Native support probe aborted', 'AbortError')
}
