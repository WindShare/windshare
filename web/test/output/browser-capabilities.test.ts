import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  probeBrowserOutputCapabilities,
  type BrowserOutputWindow,
} from '../../src/output/backends/contract'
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

function validDirectoryHandle(): FileSystemDirectoryHandle {
  return { getDirectoryHandle: vi.fn() } as unknown as FileSystemDirectoryHandle
}

describe('probeBrowserOutputCapabilities', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('enables OPFS and estimates available storage when both worker and OPFS root succeed', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn().mockResolvedValue(validDirectoryHandle())
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 250_000 })
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort)
    // Both probes start synchronously so worker spawn and root access run in parallel.
    expect(workers).toHaveLength(1)
    expect(getDirectory).toHaveBeenCalledTimes(1)
    expect(workers[0]!.terminated).toBe(false)

    workers[0]!.onmessage?.({ data: true } as MessageEvent<unknown>)
    const caps = await pending

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: true,
      portable: true,
      availableStorageBytes: 750_000n,
    })
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).toHaveBeenCalledTimes(1)
  })

  it.each([
    ['UnknownError', new DOMException('The operation failed for an unknown transient reason (e.g. out of memory).', 'UnknownError')],
    ['SecurityError', new DOMException('OPFS is disallowed in private browsing', 'SecurityError')],
  ])('falls back to portable and cancels the probe worker when getDirectory() rejects with %s', async (_name, rejection) => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn().mockRejectedValue(rejection)
    const estimate = vi.fn().mockResolvedValue({ quota: 1_048_576_000, usage: 0 })
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const caps = await probeBrowserOutputCapabilities(windowPort)

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers).toHaveLength(1)
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).not.toHaveBeenCalled()
  })

  it('catches synchronous throws from getDirectory() and terminates the probe worker', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn(() => {
      throw new DOMException('Blocked by storage policy', 'SecurityError')
    })
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 0 })
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const caps = await probeBrowserOutputCapabilities(windowPort)

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers).toHaveLength(1)
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).not.toHaveBeenCalled()
  })

  it.each([
    ['null', null],
    ['undefined', undefined],
    ['an object missing getDirectoryHandle', {}],
  ])('disables OPFS when getDirectory() resolves to %s', async (_label, handle) => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn().mockResolvedValue(handle as unknown as FileSystemDirectoryHandle)
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 0 })
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const caps = await probeBrowserOutputCapabilities(windowPort)

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(workers).toHaveLength(1)
    expect(workers[0]!.terminated).toBe(true)
    expect(estimate).not.toHaveBeenCalled()
  })

  it('settles immediately to opfs: false when worker reports unsupported even if getDirectory() hangs', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    let rejectLate!: (error: unknown) => void
    const getDirectory = vi.fn(() => new Promise<FileSystemDirectoryHandle>((_resolve, reject) => {
      rejectLate = reject
    }))
    const estimate = vi.fn()
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort)
    workers[0]!.onmessage?.({ data: false } as MessageEvent<unknown>)
    const caps = await pending

    // A late rejection from an abandoned getDirectory() call must not surface as unhandled.
    rejectLate(new DOMException('Late rejection', 'UnknownError'))
    await Promise.resolve()

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(estimate).not.toHaveBeenCalled()
  })

  it('rejects immediately on pre-aborted signal without spawning a worker or calling getDirectory()', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn().mockResolvedValue(validDirectoryHandle())
    const windowPort = createWindowPort({ getDirectory, Worker })
    const controller = new AbortController()
    const reason = new DOMException('Cancelled before start', 'AbortError')
    controller.abort(reason)

    await expect(probeBrowserOutputCapabilities(windowPort, controller.signal)).rejects.toBe(reason)
    expect(workers).toHaveLength(0)
    expect(getDirectory).not.toHaveBeenCalled()
  })

  it('aborts promptly while getDirectory() is pending and terminates any live worker', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    let rejectLate!: (error: unknown) => void
    const getDirectory = vi.fn(() => new Promise<FileSystemDirectoryHandle>((_resolve, reject) => {
      rejectLate = reject
    }))
    const windowPort = createWindowPort({ getDirectory, Worker })
    const controller = new AbortController()
    const reason = new DOMException('Coordinator disposed', 'AbortError')

    const pending = probeBrowserOutputCapabilities(windowPort, controller.signal)
    expect(workers).toHaveLength(1)
    expect(workers[0]!.terminated).toBe(false)

    controller.abort(reason)
    await expect(pending).rejects.toBe(reason)
    expect(workers[0]!.terminated).toBe(true)

    rejectLate(new DOMException('Late rejection after abort', 'UnknownError'))
    await Promise.resolve()
  })

  it('aborts promptly when signal fires after worker completes while getDirectory() is still pending', async () => {
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn(() => new Promise<FileSystemDirectoryHandle>(() => undefined))
    const windowPort = createWindowPort({ getDirectory, Worker })
    const controller = new AbortController()
    const reason = new DOMException('Aborted waiting for OPFS root', 'AbortError')

    const pending = probeBrowserOutputCapabilities(windowPort, controller.signal)
    workers[0]!.onmessage?.({ data: true } as MessageEvent<unknown>)
    await Promise.resolve()

    controller.abort(reason)
    await expect(pending).rejects.toBe(reason)
  })

  it('disables OPFS when getDirectory() times out', async () => {
    vi.useFakeTimers()
    const { Worker, workers } = createDeferredProbeWorker()
    const getDirectory = vi.fn(() => new Promise<FileSystemDirectoryHandle>(() => undefined))
    const estimate = vi.fn()
    const windowPort = createWindowPort({ getDirectory, estimate, Worker })

    const pending = probeBrowserOutputCapabilities(windowPort)
    workers[0]!.onmessage?.({ data: true } as MessageEvent<unknown>)
    await vi.advanceTimersByTimeAsync(NATIVE_SUPPORT_PROBE_TIMEOUT_MS)

    const caps = await pending
    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(estimate).not.toHaveBeenCalled()
  })

  it('skips getDirectory() when Dedicated Workers are unavailable', async () => {
    const getDirectory = vi.fn().mockResolvedValue(validDirectoryHandle())
    const estimate = vi.fn().mockResolvedValue({ quota: 1_000_000, usage: 0 })
    const windowPort = createWindowPort({ getDirectory, estimate })

    const caps = await probeBrowserOutputCapabilities(windowPort)

    expect(caps).toEqual({
      indexedDb: true,
      fsa: false,
      opfs: false,
      portable: true,
      availableStorageBytes: null,
    })
    expect(getDirectory).not.toHaveBeenCalled()
    expect(estimate).not.toHaveBeenCalled()
  })
})
