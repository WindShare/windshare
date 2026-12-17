import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  probeBrowserOutputCapabilities,
  type BrowserOutputWindow,
} from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import type { NativeSupportProbeResult } from '../../src/output/native-object/contracts'
import {
  NATIVE_SUPPORT_PROBE_TIMEOUT_MS,
  type NativeSupportWorker,
} from '../../src/output/native-object/support'

interface DeferredProbeWorker extends NativeSupportWorker {
  terminated: boolean
}

function createDeferredProbeWorker() {
  const workers: DeferredProbeWorker[] = []
  const Worker = class implements DeferredProbeWorker {
    onmessage: ((event: MessageEvent<unknown>) => void) | null = null
    onerror: ((event: ErrorEvent) => void) | null = null
    onmessageerror: ((event: MessageEvent<unknown>) => void) | null = null
    terminated = false

    constructor() {
      workers.push(this)
    }

    terminate(): void {
      this.terminated = true
    }
  } as unknown as NonNullable<BrowserOutputWindow['Worker']>
  return { Worker, workers }
}

function createWindowPort(options: Readonly<{
  getDirectory?: () => Promise<FileSystemDirectoryHandle>
  estimate?: () => Promise<StorageEstimate>
  Worker?: BrowserOutputWindow['Worker']
}> = {}): BrowserOutputWindow {
  return {
    indexedDB: { open: vi.fn() } as unknown as IDBFactory,
    URL: { createObjectURL: vi.fn(), revokeObjectURL: vi.fn() },
    document: { createElement: vi.fn() } as unknown as Document,
    navigator: {
      storage: {
        ...(options.getDirectory === undefined ? {} : { getDirectory: options.getDirectory }),
        ...(options.estimate === undefined ? {} : { estimate: options.estimate }),
      } as unknown as StorageManager,
    },
    ...(options.Worker === undefined ? {} : { Worker: options.Worker }),
  }
}

describe('probeBrowserOutputCapabilities', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('delegates OPFS probing solely to the worker and estimates available storage on supported replies', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn()
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 250_000 })
    const traces: OutputTraceEvent[] = []
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort, undefined, {
      trace: { current: event => { traces.push(event) } },
    })
    expect(workers).toHaveLength(1)
    expect(getDirectory).not.toHaveBeenCalled()
    expect(workers[0]!.terminated).toBe(false)

    workers[0]!.onmessage?.({ data: { kind: 'supported' } satisfies NativeSupportProbeResult } as MessageEvent<unknown>)
    const caps = await pending

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: true,
      portable: true,
      availableStorageBytes: 750_000n,
    })
    expect(workers[0]!.terminated).toBe(true)
    expect(getDirectory).not.toHaveBeenCalled()
    expect(estimate).toHaveBeenCalledTimes(1)
    expect(traces).toEqual([])
  })

  it.each([
    ['dom_unknown'],
    ['security'],
  ] as const)('falls back to portable and traces unsupported worker OPFS probe (%s)', async errorClass => {
    const { Worker, workers } = createDeferredProbeWorker()
    const estimate = vi.fn().mockResolvedValue({ quota: 1_048_576_000, usage: 0 })
    const traces: OutputTraceEvent[] = []
    const outcomes: NativeSupportProbeResult[] = []
    const windowPort = createWindowPort({ getDirectory: vi.fn(), estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort, undefined, {
      trace: { current: event => { traces.push(event) } },
      onOpfsOutcome: outcome => { outcomes.push(outcome) },
    })
    const reply: NativeSupportProbeResult = { kind: 'unsupported', stage: 'storage', errorClass }
    workers[0]!.onmessage?.({ data: reply } as MessageEvent<unknown>)
    const caps = await pending

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).not.toHaveBeenCalled()
    expect(outcomes).toEqual([reply])
    expect(traces).toEqual([
      {
        eventName: 'output_reservation',
        payload: {
          backend: 'origin_private',
          transition: 'opfs_probe_unsupported',
          stage: 'storage',
          error_class: errorClass,
        },
      },
    ])
  })

  it('keeps OPFS enabled with 0n available storage when probing hits origin quota', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 0 })
    const traces: OutputTraceEvent[] = []
    const windowPort = createWindowPort({ getDirectory: vi.fn(), estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort, undefined, {
      trace: { current: event => { traces.push(event) } },
    })
    workers[0]!.onmessage?.({
      data: { kind: 'quota-exceeded', stage: 'storage' } satisfies NativeSupportProbeResult,
    } as MessageEvent<unknown>)
    const caps = await pending

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: true,
      portable: true,
      availableStorageBytes: 0n,
    })
    expect(estimate).not.toHaveBeenCalled()
    expect(traces).toEqual([
      {
        eventName: 'output_reservation',
        payload: {
          backend: 'origin_private',
          transition: 'opfs_probe_quota_exceeded',
          stage: 'storage',
          error_class: 'quota_exceeded',
        },
      },
    ])
  })

  it('disables OPFS and reports a transient outcome when the worker probe times out', async () => {
    vi.useFakeTimers()
    const { Worker, workers } = createDeferredProbeWorker()
    const estimate = vi.fn()
    const traces: OutputTraceEvent[] = []
    const outcomes: NativeSupportProbeResult[] = []
    const windowPort = createWindowPort({ getDirectory: vi.fn(), estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort, undefined, {
      trace: { current: event => { traces.push(event) } },
      onOpfsOutcome: outcome => { outcomes.push(outcome) },
    })
    await vi.advanceTimersByTimeAsync(NATIVE_SUPPORT_PROBE_TIMEOUT_MS)

    const caps = await pending
    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).not.toHaveBeenCalled()
    expect(outcomes).toEqual([{ kind: 'transient', stage: 'worker', errorClass: 'timeout' }])
    expect(traces).toEqual([
      {
        eventName: 'output_reservation',
        payload: {
          backend: 'origin_private',
          transition: 'opfs_probe_transient',
          stage: 'worker',
          error_class: 'timeout',
        },
      },
    ])
  })

  it('rejects immediately on pre-aborted signal without spawning a worker', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const windowPort = createWindowPort({ getDirectory: vi.fn(), Worker })
    const controller = new AbortController()
    const reason = new DOMException('Cancelled before start', 'AbortError')
    controller.abort(reason)

    await expect(probeBrowserOutputCapabilities(windowPort, controller.signal)).rejects.toBe(reason)
    expect(workers).toHaveLength(0)
  })

  it('aborts promptly while the probe worker is pending and terminates it', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const windowPort = createWindowPort({ getDirectory: vi.fn(), Worker })
    const controller = new AbortController()
    const reason = new DOMException('Coordinator disposed', 'AbortError')

    const pending = probeBrowserOutputCapabilities(windowPort, controller.signal)
    expect(workers).toHaveLength(1)
    expect(workers[0]!.terminated).toBe(false)

    controller.abort(reason)
    await expect(pending).rejects.toBe(reason)
    expect(workers[0]!.terminated).toBe(true)
  })

  it('skips spawning a worker when storage.getDirectory is unavailable', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const estimate = vi.fn()
    const traces: OutputTraceEvent[] = []
    const windowPort = createWindowPort({ estimate, Worker })

    const caps = await probeBrowserOutputCapabilities(windowPort, undefined, {
      trace: { current: event => { traces.push(event) } },
    })

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers).toHaveLength(0)
    expect(estimate).not.toHaveBeenCalled()
    expect(traces).toEqual([
      {
        eventName: 'output_reservation',
        payload: {
          backend: 'origin_private',
          transition: 'opfs_probe_unsupported',
          stage: 'storage',
        },
      },
    ])
  })

  it('skips storage estimation when Dedicated Workers are unavailable', async () => {
    const estimate = vi.fn()
    const windowPort = createWindowPort({ getDirectory: vi.fn(), estimate })

    const caps = await probeBrowserOutputCapabilities(windowPort)

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(estimate).not.toHaveBeenCalled()
  })
})
