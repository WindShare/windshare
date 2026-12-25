import { afterEach, assert, describe, expect, it, vi } from 'vitest'
import type { BrowseDirectory, JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import * as sessions from '../../src/application/receive/session-opener'
import { SaveUnavailableError } from '../../src/application/receive/single-file'
import { SelectionPolicy } from '../../src/catalog/selection'
import { PORTABLE_MAX_BYTES } from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { mapReceiverFailure } from '../../src/ui/controller/failures'
import { presentSavingActions } from '../../src/ui/saving'
import { createMockDownloadWindow } from '../output/opfs-fixture'
import { deferred, makeFileEntry, waitForSnapshot } from './receive-coordinator-fixture'

const DESKTOP_CHROME = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/150.0.0.0 Safari/537.36'
const ANDROID_CHROME = 'Mozilla/5.0 (Linux; Android 10; K) Chrome/150.0 Mobile Safari/537.36'
const WEBVIEW = 'Mozilla/5.0 (Linux; Android 10; K; wv) Version/4.0 Chrome/150.0 Mobile Safari/537.36'

async function setup(userAgent = DESKTOP_CHROME, knownBytes = 100n) {
  const file = makeFileEntry(1, 'notes.txt', knownBytes)
  const dir: BrowseDirectory = Object.freeze({
    id: new Uint8Array(16).fill(2),
    idText: 'root-1',
    path: Object.freeze([]),
    ancestry: Object.freeze(['root-1']),
  })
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
    if (offers?.kind !== 'ready') return null
    return [offers.primary, ...offers.alternatives].map(choice => choice.choiceId)
  }
  return { coordinator, picker, open, errors, trace, choices, settled, file, dir }
}

describe('directory picker availability', () => {
  afterEach(() => vi.restoreAllMocks())

  it.each([WEBVIEW, ANDROID_CHROME + ' Via/7.0'])(
    'ranks ZIP first in a WebView, preserves scope labels, and promotes folder after a successful pick (%s)',
    async ua => {
      const { coordinator, picker, choices, settled, open } = await setup(ua)
      expect(choices()).toEqual(['portable:zip', 'fsa:tree'])
      expect(picker).not.toHaveBeenCalled()

      const presented = presentSavingActions({
        offers: coordinator.getSnapshot().offers,
        actionLabel: 'Download this folder',
        scope: 'current-folder',
      })
      expect(presented.primary?.label).toBe('Download this folder')
      expect(presented.alternatives.map(group => group.kind)).toEqual(['zip', 'folder'])
      expect(presented.transition.reason).toBe('eligible-route')

      const handle = { kind: 'directory' } as FileSystemDirectoryHandle
      picker.mockResolvedValue(handle)
      expect(coordinator.startDownload('fsa:tree')).toBe(true)
      expect(picker).toHaveBeenCalledWith({ mode: 'readwrite' })
      await settled()
      expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'fsa', parentHandle: handle }))
      expect(choices()?.[0]).toBe('fsa:tree')
      await coordinator.dispose()
    },
  )

  it('preserves permissionDenied and keeps direct folder primary on desktop NotAllowedError and SecurityError', async () => {
    const { coordinator, picker, choices, settled, errors, open } = await setup(DESKTOP_CHROME)
    picker.mockRejectedValueOnce(new DOMException('Permission denied', 'NotAllowedError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()

    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(open).not.toHaveBeenCalled()
    expect(errors).toHaveBeenCalledTimes(1)
    expect(mapReceiverFailure(errors.mock.calls[0]?.[0], String)).toMatchObject({ kind: 'permissionDenied' })

    picker.mockRejectedValueOnce(new DOMException('Gesture required', 'SecurityError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()

    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(errors).toHaveBeenCalledTimes(2)
    await coordinator.dispose()
  })

  it('offers a one-click ZIP alternative after an immediate abort on non-WebView hosts without poisoning desktop capabilities', async () => {
    const { coordinator, picker, choices, settled, errors, open, trace } = await setup(DESKTOP_CHROME)
    const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
    picker.mockRejectedValue(new DOMException('private detail', 'AbortError'))

    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    clock.mockReturnValue(6)
    await settled()

    expect(open).not.toHaveBeenCalled()
    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(trace.at(-1)?.payload).toMatchObject({
      transition: 'picker_rejected',
      picker_attempt: 1,
      choice_id: 'fsa:tree',
      error_class: 'abort',
      reason: 'immediate-abort',
      elapsed_ms: 6,
    })
    expect(JSON.stringify(trace)).not.toContain('private detail')

    const failure = mapReceiverFailure(errors.mock.calls[0]?.[0], String)
    assert(typeof failure !== 'string' && failure.kind === 'save-alternative')
    expect(failure.reason).toBe('folder-picker-unavailable')
    expect(failure.choice.choiceId).toBe('portable:zip')

    failure.retry()
    await settled()
    expect(open).toHaveBeenCalledWith(expect.objectContaining({
      backend: 'portable',
      task: expect.objectContaining({ artifact: expect.objectContaining({ kind: 'zip-archive' }) }),
    }))
    expect(picker).toHaveBeenCalledTimes(1)
    await coordinator.dispose()
  })

  it.each(['not-supported', 'empty-handle-slow'] as const)(
    'downgrades FSA on deterministic %s and offers an explicit non-FSA alternative',
    async mode => {
      const { coordinator, picker, choices, settled, errors, open, trace } = await setup(DESKTOP_CHROME)
      const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
      if (mode === 'not-supported') {
        picker.mockRejectedValue(new DOMException('Unavailable', 'NotSupportedError'))
      } else {
        picker.mockImplementation(async () => {
          clock.mockReturnValue(2_000)
          return null as unknown as FileSystemDirectoryHandle
        })
      }

      expect(coordinator.startDownload('fsa:tree')).toBe(true)
      await settled()

      expect(open).not.toHaveBeenCalled()
      expect(choices()).toEqual(['portable:zip'])
      expect(trace).toContainEqual({
        eventName: 'output_reservation',
        payload: {
          backend: 'file_system_access',
          transition: 'capability_downgraded',
          error_class: 'not_supported',
        },
      })
      const failure = mapReceiverFailure(errors.mock.calls[0]?.[0], String)
      assert(typeof failure !== 'string' && failure.kind === 'save-alternative')
      expect(failure.reason).toBe('folder-picker-unavailable')
      expect(failure.choice.choiceId).toBe('portable:zip')

      failure.retry()
      await settled()
      expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'portable' }))
      await coordinator.dispose()
    },
  )

  it('downgrades FSA and surfaces portable-limit-exceeded when oversized sync/async WebView rejections leave no ZIP route', async () => {
    const syncCase = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    syncCase.picker.mockImplementation(() => { throw new DOMException('Unavailable', 'NotSupportedError') })
    expect(syncCase.choices()).toEqual(['fsa:tree'])
    expect(syncCase.coordinator.startDownload('fsa:tree')).toBe(false)
    expect(syncCase.coordinator.getSnapshot().activation).toBeNull()
    expect(syncCase.errors).toHaveBeenCalledWith(expect.any(SaveUnavailableError))
    expect((syncCase.errors.mock.calls[0]?.[0] as SaveUnavailableError).reason).toBe('portable-limit-exceeded')
    expect(syncCase.coordinator.getSnapshot().offers).toMatchObject({
      kind: 'unavailable',
      reason: 'portable-limit-exceeded',
    })
    expect(syncCase.open).not.toHaveBeenCalled()
    await syncCase.coordinator.dispose()

    const webViewAbort = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
    webViewAbort.picker.mockRejectedValue(new DOMException('Cancelled by host', 'AbortError'))
    expect(webViewAbort.coordinator.startDownload('fsa:tree')).toBe(true)
    clock.mockReturnValue(5)
    await webViewAbort.settled()
    expect(webViewAbort.errors).toHaveBeenCalledWith(expect.any(SaveUnavailableError))
    expect((webViewAbort.errors.mock.calls[0]?.[0] as SaveUnavailableError).reason).toBe('portable-limit-exceeded')
    expect(webViewAbort.coordinator.getSnapshot().offers).toMatchObject({
      kind: 'unavailable',
      reason: 'portable-limit-exceeded',
    })
    await webViewAbort.coordinator.dispose()
  })

  it('handles single-file FSA rejections symmetrically without silent WebView failures', async () => {
    const { coordinator, picker, errors, settled, file, dir } = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    const clock = vi.spyOn(performance, 'now').mockReturnValue(0)
    picker.mockRejectedValue(new DOMException('Host aborted', 'AbortError'))

    const asyncErrors: unknown[] = []
    expect(coordinator.startSingleFileDownload(file, dir, {
      onAsyncError: err => { asyncErrors.push(err) },
    })).toEqual({ kind: 'waiting-picker' })
    clock.mockReturnValue(4)
    await settled()

    expect(asyncErrors).toHaveLength(1)
    expect(asyncErrors[0]).toBeInstanceOf(SaveUnavailableError)
    expect((asyncErrors[0] as SaveUnavailableError).reason).toBe('portable-limit-exceeded')
    expect(errors).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it('leaves the default alone for stale requests, ordinary cancellation, and oversized non-WebView immediate abort', async () => {
    const { coordinator, picker, choices, settled, errors, open } = await setup(DESKTOP_CHROME)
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
    expect(choices()?.[0]).toBe('fsa:tree')
    expect(errors).not.toHaveBeenCalled()
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()

    const oversizedDesktop = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    const fastClock = vi.spyOn(performance, 'now').mockReturnValue(0)
    oversizedDesktop.picker.mockRejectedValue(new DOMException('Cancelled', 'AbortError'))
    expect(oversizedDesktop.coordinator.startDownload('fsa:tree')).toBe(true)
    fastClock.mockReturnValue(3)
    await oversizedDesktop.settled()
    expect(oversizedDesktop.choices()).toEqual(['fsa:tree'])
    expect(oversizedDesktop.errors).not.toHaveBeenCalled()
    await oversizedDesktop.coordinator.dispose()
  })
})
