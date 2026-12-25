import { afterEach, describe, expect, it, vi } from 'vitest'
import type { JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import * as sessions from '../../src/application/receive/session-opener'
import { SelectionPolicy } from '../../src/catalog/selection'
import { PORTABLE_MAX_BYTES } from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { createMockDownloadWindow } from '../output/opfs-fixture'
import { deferred, waitForSnapshot } from './receive-coordinator-fixture'

const ANDROID_CHROME = 'Mozilla/5.0 (Linux; Android 10; K) Chrome/150.0 Mobile Safari/537.36'
const WEBVIEW = 'Mozilla/5.0 (Linux; Android 10; K; wv) Version/4.0 Chrome/150.0 Mobile Safari/537.36'

async function setup(userAgent = ANDROID_CHROME, knownBytes = 100n) {
  const joined = {
    descriptor: { shareInstanceId: 'share-1', syntheticRootId: 'root-1' },
    selection: new SelectionPolicy(true),
    inspectSelection: async () => ({
      kind: 'tree', suggestedName: 'Album', rootPath: ['Album'], knownFileCount: 2, knownBytes, complete: true,
    }),
  } as unknown as JoinedBrowserShare
  const picker = vi.fn<() => Promise<FileSystemDirectoryHandle>>()
  const errors = vi.fn()
  const trace: OutputTraceEvent[] = []
  const open = vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValue(new Error('stop at session boundary'))
  const coordinator = new ReceiveCoordinator({
    windowPort: {
      ...createMockDownloadWindow().windowPort,
      indexedDB: { open: vi.fn() } as unknown as IDBFactory,
      navigator: { userAgent },
      showDirectoryPicker: picker,
    },
    currentJoinedShare: () => joined,
    onActionError: errors,
    outputTrace: { current: event => { trace.push(event) } },
  })
  coordinator.refreshOffers(joined)
  await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
  const settled = () => waitForSnapshot(coordinator, s => s.activation === null)
  const choices = () => {
    const offers = coordinator.getSnapshot().offers
    if (offers?.kind !== 'ready') throw new Error('expected ready offers')
    return [offers.primary, ...offers.alternatives].map(choice => choice.choiceId)
  }
  return { coordinator, picker, open, errors, trace, choices, settled }
}

describe('directory picker availability', () => {
  afterEach(() => vi.restoreAllMocks())

  it.each([WEBVIEW, ANDROID_CHROME + ' Via/7.0'])('ranks ZIP first in a WebView and learns from a manual folder selection (%s)', async ua => {
    const { coordinator, picker, choices, settled, open } = await setup(ua)
    expect(choices()).toEqual(['portable:zip', 'fsa:tree'])
    expect(picker).not.toHaveBeenCalled()
    const handle = { kind: 'directory' } as FileSystemDirectoryHandle
    picker.mockResolvedValue(handle)
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    expect(picker).toHaveBeenCalledWith({ mode: 'readwrite' })
    await settled()
    expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'fsa', parentHandle: handle }))
    expect(choices()[0]).toBe('fsa:tree')
    await coordinator.dispose()
  })

  it.each(['abort', 'empty'])('recommends ZIP after an immediate %s but opens nothing until a new click', async outcome => {
    const { coordinator, picker, choices, settled, errors, open, trace } = await setup()
    const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
    if (outcome === 'abort') picker.mockRejectedValue(new DOMException('private detail', 'AbortError'))
    else picker.mockResolvedValue(null as unknown as FileSystemDirectoryHandle)
    expect(choices()[0]).toBe('fsa:tree')
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    clock.mockReturnValue(6)
    await settled()
    expect(open).not.toHaveBeenCalled()
    expect(errors).toHaveBeenCalledWith(expect.objectContaining({ reason: 'folder-picker-unavailable' }))
    expect(choices()).toEqual(['portable:zip', 'fsa:tree'])
    expect(trace.at(-1)?.payload).toMatchObject({
      transition: 'picker_rejected', picker_attempt: 1, choice_id: 'fsa:tree', error_class: 'abort', elapsed_ms: 6,
    })
    expect(JSON.stringify(trace)).not.toContain('private detail')
    expect(coordinator.startDownload(choices()[0]!)).toBe(true)
    await settled()
    expect(open).toHaveBeenCalledWith(expect.objectContaining({
      backend: 'portable', task: expect.objectContaining({ artifact: expect.objectContaining({ kind: 'zip-archive' }) }),
    }))
    expect(picker).toHaveBeenCalledTimes(1)
    await coordinator.dispose()
  })

  it('leaves the default alone for stale requests and ordinary cancellation', async () => {
    const { coordinator, picker, choices, settled, errors, open } = await setup()
    const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
    const stale = deferred<FileSystemDirectoryHandle>()
    const current = deferred<FileSystemDirectoryHandle>()
    picker.mockReturnValueOnce(stale.promise).mockReturnValueOnce(current.promise)
    coordinator.startDownload('fsa:tree')
    coordinator.cancelActivation()
    coordinator.startDownload('fsa:tree')
    stale.reject(new DOMException('Unavailable', 'NotSupportedError'))
    clock.mockReturnValue(2_000)
    current.reject(new DOMException('Cancelled', 'AbortError'))
    await settled()
    expect(choices()[0]).toBe('fsa:tree')
    expect(errors).not.toHaveBeenCalled()
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it('surfaces synchronous rejection without offering an oversized portable ZIP', async () => {
    const { coordinator, picker, choices, errors, open } = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    picker.mockImplementation(() => { throw new DOMException('Unavailable', 'NotSupportedError') })
    expect(choices()).toEqual(['fsa:tree'])
    expect(coordinator.startDownload('fsa:tree')).toBe(false)
    expect(coordinator.getSnapshot().activation).toBeNull()
    expect(errors).toHaveBeenCalledWith(expect.objectContaining({ reason: 'folder-picker-unavailable' }))
    expect(choices()).toEqual(['fsa:tree'])
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })
})
