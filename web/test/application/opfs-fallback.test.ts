import { afterEach, describe, expect, it, vi } from 'vitest'
import { BrowserCapabilityCache } from '../../src/application/receive/capability-cache'
import { openNewOutputSessionWithFallback } from '../../src/application/receive/session-opener'
import { SaveUnavailableError } from '../../src/application/receive/single-file'
import {
  PORTABLE_MAX_BYTES,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
} from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import type { NativeSupportProbeResult } from '../../src/output/native-object/contracts'
import { NativeOutputInitializationError } from '../../src/output/native-object/errors'
import { NATIVE_SUPPORT_PROBE_TIMEOUT_MS, type NativeSupportWorker } from '../../src/output/native-object/support'
import type { ReceiveStore } from '../../src/output/store/database'
import { initialReceiveState } from '../../src/transfer/state'
import { createMemoryOPFSEnv, createMockDownloadWindow, MemoryReceiveStore } from '../output/opfs-fixture'

function createDeferredWorkers() {
  const workers: Array<NativeSupportWorker & { terminated: boolean }> = []
  const Worker = class implements NativeSupportWorker {
    onmessage: ((event: MessageEvent<unknown>) => void) | null = null
    onerror: ((event: ErrorEvent) => void) | null = null
    onmessageerror: ((event: MessageEvent<unknown>) => void) | null = null
    terminated = false
    constructor() { workers.push(this) }
    terminate(): void { this.terminated = true }
  } as unknown as NonNullable<BrowserOutputWindow['Worker']>
  return { Worker, workers }
}

describe('BrowserCapabilityCache OPFS reprobe and downgrade', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('keeps portable usable after a transient OPFS probe timeout and recovers OPFS on a later warmup', async () => {
    vi.useFakeTimers()
    const { Worker, workers } = createDeferredWorkers()
    const estimate = vi.fn().mockResolvedValue({ quota: 500_000_000, usage: 100_000_000 })
    const onStateChange = vi.fn()
    const onCapabilitiesChanged = vi.fn()
    const windowPort: BrowserOutputWindow = {
      indexedDB: { open: vi.fn() } as unknown as IDBFactory,
      URL: { createObjectURL: vi.fn(), revokeObjectURL: vi.fn() },
      document: { createElement: vi.fn() } as unknown as Document,
      navigator: {
        storage: {
          getDirectory: vi.fn(),
          estimate,
        } as unknown as StorageManager,
      },
      Worker,
    }
    const cache = new BrowserCapabilityCache({
      windowPort,
      signal: new AbortController().signal,
      isDisposed: () => false,
      onStateChange,
      onCapabilitiesChanged,
    })

    const initial = cache.ensure()
    await vi.advanceTimersByTimeAsync(NATIVE_SUPPORT_PROBE_TIMEOUT_MS)
    expect(await initial).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(cache.state).toBe('ready')

    // Subsequent warmup silently re-probes OPFS and upgrades capabilities once the worker responds.
    const reprobe = cache.refreshReadyCapabilities()
    expect(workers).toHaveLength(2)
    workers[1]!.onmessage?.({
      data: { kind: 'supported' } satisfies NativeSupportProbeResult,
    } as MessageEvent<unknown>)
    await reprobe

    expect(cache.value).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: true,
      portable: true,
      availableStorageBytes: 400_000_000n,
    })
    expect(onCapabilitiesChanged).toHaveBeenCalledTimes(1)
  })

  it('downgrades cached OPFS capability with trace evidence and notifies offer replanning', async () => {
    const { Worker, workers } = createDeferredWorkers()
    const traces: OutputTraceEvent[] = []
    const onCapabilitiesChanged = vi.fn()
    const windowPort: BrowserOutputWindow = {
      indexedDB: { open: vi.fn() } as unknown as IDBFactory,
      URL: { createObjectURL: vi.fn(), revokeObjectURL: vi.fn() },
      document: { createElement: vi.fn() } as unknown as Document,
      navigator: {
        storage: { getDirectory: vi.fn() } as unknown as StorageManager,
      },
      Worker,
    }
    const cache = new BrowserCapabilityCache({
      windowPort,
      signal: new AbortController().signal,
      outputTrace: { current: event => { traces.push(event) } },
      isDisposed: () => false,
      onStateChange: vi.fn(),
      onCapabilitiesChanged,
    })

    const ensurePromise = cache.ensure()
    workers[0]!.onmessage?.({
      data: { kind: 'supported' } satisfies NativeSupportProbeResult,
    } as MessageEvent<unknown>)
    await ensurePromise
    expect(cache.value?.opfs).toBe(true)

    cache.markOpfsUnavailable('not_supported')

    expect(cache.value).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(onCapabilitiesChanged).toHaveBeenCalledTimes(1)
    expect(traces).toContainEqual({
      eventName: 'output_reservation',
      payload: {
        backend: 'origin_private',
        transition: 'capability_downgraded',
        error_class: 'not_supported',
      },
    })
  })
})

describe('openNewOutputSessionWithFallback', () => {
  const baseSelection = Object.freeze({
    shareInstance: 'share-1',
    syntheticRoot: 'root',
    defaultSelected: true,
    rules: Object.freeze([]),
  })

  function baseInput(options: Readonly<{
    estimatedBytes: bigint
    caps: BrowserOutputCapabilities
    openNativeObjectError: unknown
  }>) {
    const { env } = createMemoryOPFSEnv()
    const { windowPort } = createMockDownloadWindow()
    const store = new MemoryReceiveStore() as unknown as ReceiveStore
    const traces: OutputTraceEvent[] = []
    let currentCaps: BrowserOutputCapabilities = options.caps
    const onOpfsUnavailable = vi.fn(() => {
      currentCaps = Object.freeze({ ...currentCaps, opfs: false, availableStorageBytes: null })
    })
    const onQuotaExceeded = vi.fn(async () => undefined)
    const capabilities = {
      get value() { return currentCaps },
      markOpfsUnavailable: onOpfsUnavailable,
      refreshStorageEstimate: onQuotaExceeded,
    }
    const taskId = 'opfs-task-1'
    return {
      traces,
      onOpfsUnavailable,
      onQuotaExceeded,
      input: {
        signal: new AbortController().signal,
        backend: 'opfs' as const,
        task: {
          taskId,
          selectionKey: 'sel-1',
          selection: baseSelection,
          artifact: { kind: 'original-file' as const, name: 'clip.mp4', singleFileId: 'f1', singleFileSize: options.estimatedBytes },
          lifecycle: initialReceiveState(taskId),
        },
        portableSelection: baseSelection,
        estimatedBytes: options.estimatedBytes,
        parentHandle: undefined,
        windowPort: windowPort as unknown as BrowserOutputWindow,
        opfsEnv: {
          ...env,
          openNativeObject: async () => { throw options.openNativeObjectError },
        },
        outputTrace: { current: (event: OutputTraceEvent) => { traces.push(event) } },
        openStoreOptional: async () => store,
        requireStore: async () => store,
        waitForTaskWrites: async () => undefined,
        capabilities,
        canStartFallback: () => true,
      },
    }
  }

  it('downgrades OPFS and transparently falls back to portable for selections within the portable limit', async () => {
    const initError = new NativeOutputInitializationError(
      new DOMException('Origin Private File System sync access is asynchronous', 'NotSupportedError'),
    )
    const { input, traces, onOpfsUnavailable } = baseInput({
      estimatedBytes: 24n * 1024n * 1024n,
      caps: { indexedDb: true, fsa: false, opfs: true, portable: true, availableStorageBytes: 200n * 1024n * 1024n },
      openNativeObjectError: initError,
    })

    const opened = await openNewOutputSessionWithFallback(input)
    expect(opened).toBeDefined()
    expect(opened!.session.backend).toBe('portable')
    expect(opened!.session.taskId).not.toBe('opfs-task-1')
    expect(onOpfsUnavailable).toHaveBeenCalledWith('not_supported')
    expect(traces).toContainEqual(expect.objectContaining({
      eventName: 'output_reservation',
      payload: expect.objectContaining({
        backend: 'origin_private',
        task_id: 'opfs-task-1',
        transition: 'fallback_portable',
        error_class: 'not_supported',
      }),
    }))
    await opened!.session.close()
  })

  it('downgrades OPFS and surfaces SaveUnavailableError(portable-limit-exceeded) when >64 MiB and FSA is unavailable', async () => {
    const initError = new NativeOutputInitializationError(
      new DOMException('invalid platform file handle', 'UnknownError'),
    )
    const { input, onOpfsUnavailable } = baseInput({
      estimatedBytes: PORTABLE_MAX_BYTES + 1n,
      caps: { indexedDb: true, fsa: false, opfs: true, portable: true, availableStorageBytes: 500n * 1024n * 1024n },
      openNativeObjectError: initError,
    })

    const caught = await openNewOutputSessionWithFallback(input).catch((error: unknown) => error)
    expect(onOpfsUnavailable).toHaveBeenCalledWith('dom_unknown')
    expect(caught).toBeInstanceOf(SaveUnavailableError)
    expect((caught as SaveUnavailableError).reason).toBe('portable-limit-exceeded')
  })

  it('downgrades OPFS without claiming browser-wide unavailability when FSA remains available', async () => {
    const initError = new NativeOutputInitializationError(
      new DOMException('Backend does not support this operation', 'NotSupportedError'),
    )
    const { input, onOpfsUnavailable } = baseInput({
      estimatedBytes: PORTABLE_MAX_BYTES + 1n,
      caps: { indexedDb: true, fsa: true, opfs: true, portable: true, availableStorageBytes: 500n * 1024n * 1024n },
      openNativeObjectError: initError,
    })

    await expect(openNewOutputSessionWithFallback(input)).rejects.toBe(initError)
    expect(onOpfsUnavailable).toHaveBeenCalledWith('not_supported')
  })

  it('preserves OPFS capability and refreshes storage estimate when initialization fails with QuotaExceededError', async () => {
    const quotaError = new DOMException('Quota exceeded', 'QuotaExceededError')
    const { input, onOpfsUnavailable, onQuotaExceeded } = baseInput({
      estimatedBytes: 24n * 1024n * 1024n,
      caps: { indexedDb: true, fsa: false, opfs: true, portable: true, availableStorageBytes: 200n * 1024n * 1024n },
      openNativeObjectError: quotaError,
    })

    await expect(openNewOutputSessionWithFallback(input)).rejects.toBe(quotaError)
    expect(onOpfsUnavailable).not.toHaveBeenCalled()
    expect(onQuotaExceeded).toHaveBeenCalledTimes(1)
  })
})
