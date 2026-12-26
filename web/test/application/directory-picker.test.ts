import { afterEach, assert, describe, expect, it, vi } from 'vitest'
import type { BrowseDirectory, BrowserReceiverGateway, JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { BrowserCapabilityCache } from '../../src/application/receive/capability-cache'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import { SaveRetryError } from '../../src/application/receive/download-launcher'
import * as sessions from '../../src/application/receive/session-opener'
import { ReceiveBlockedError, SaveUnavailableError } from '../../src/application/receive/single-file'
import { SelectionPolicy } from '../../src/catalog/selection'
import { PORTABLE_MAX_BYTES } from '../../src/output/backends/contract'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { NativeOutputInitializationError } from '../../src/output/native-object/errors'
import type { ReceiverConnectionSnapshot } from '../../src/receiver/connection-state'
import { ReceiverController, type ReceiverTraceEvent } from '../../src/ui/controller'
import { mapReceiverFailure, outcomeFailure } from '../../src/ui/controller/failures'
import { presentSavingActions } from '../../src/ui/saving'
import { createMockDownloadWindow } from '../output/opfs-fixture'
import { deferred, makeFileEntry, waitForSnapshot } from './receive-coordinator-fixture'

const DESKTOP_CHROME = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/150.0.0.0 Safari/537.36'
const ANDROID_CHROME = 'Mozilla/5.0 (Linux; Android 10; K) Chrome/150.0 Mobile Safari/537.36'
const WEBVIEW = 'Mozilla/5.0 (Linux; Android 10; K; wv) Version/4.0 Chrome/150.0 Mobile Safari/537.36'

async function setup(userAgent = DESKTOP_CHROME, knownBytes = 100n) {
  let currentNow = 0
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
      kind: 'tree', suggestedName: 'Album', rootPath: ['Album'], knownFileCount: 2,
      knownBytes, complete: true,
      knownDirectoryCount: 0, knownPathBytes: 30,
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
    pickerClock: () => currentNow,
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
  const setNow = (ms: number) => { currentNow = ms }
  return { coordinator, picker, open, errors, trace, choices, settled, setNow, file, dir, joined }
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

  it('treats desktop <100ms and synchronous AbortError as silent cancellation even when a ZIP alternative fits', async () => {
    const { coordinator, picker, choices, settled, errors, open, trace, setNow } = await setup(DESKTOP_CHROME)
    picker.mockRejectedValueOnce(new DOMException('private detail', 'AbortError'))

    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    setNow(6)
    await settled()

    expect(open).not.toHaveBeenCalled()
    expect(errors).not.toHaveBeenCalled()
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

    picker.mockImplementationOnce(() => { throw new DOMException('Cancelled', 'AbortError') })
    expect(coordinator.startDownload('fsa:tree')).toBe(false)
    expect(coordinator.getSnapshot().activation).toBeNull()
    expect(errors).not.toHaveBeenCalled()
    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    await coordinator.dispose()
  })

  it('offers an explicit ZIP retry after repeated immediate aborts without changing the primary action', async () => {
    const { coordinator, picker, choices, errors, open, settled, setNow, trace } = await setup(ANDROID_CHROME)
    picker.mockRejectedValue(new DOMException('Host cancelled', 'AbortError'))
    for (const start of [0, 460, 650, 900]) {
      setNow(start)
      const primary = choices()?.[0]
      assert(primary === 'fsa:tree')
      expect(coordinator.startDownload(primary)).toBe(true)
      setNow(start + 6)
      await settled()
    }
    expect(errors).toHaveBeenCalledTimes(2)
    expect(choices()).toEqual(['fsa:tree', 'portable:zip'])
    expect(open).not.toHaveBeenCalled()
    const retry = coordinator.getSnapshot().pendingSaveRetryId
    assert(retry !== null)
    expect(trace.some(event => event.payload.transition === 'picker_fallback_suggested')).toBe(true)
    expect(coordinator.retrySave(errors.mock.calls[0]?.[0].attemptId)).toBe(false)
    expect(coordinator.retrySave(retry)).toBe(true)
    await settled()
    expect(open).toHaveBeenCalledTimes(1)
    expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'portable' }))
    expect(picker).toHaveBeenCalledTimes(4)
    await coordinator.dispose()
  })

  it('does not accumulate aborts across a long gap, a normal cancellation or a successful pick', async () => {
    const { coordinator, picker, choices, errors, settled, setNow } = await setup()
    picker.mockRejectedValue(new DOMException('Cancelled', 'AbortError'))
    const pick = async (start: number, duration = 6) => {
      setNow(start)
      expect(coordinator.startDownload('fsa:tree')).toBe(true)
      setNow(start + duration)
      await settled()
    }
    await pick(0)
    await pick(200)
    await pick(60_000)
    await pick(60_200)
    await pick(60_400, 800)
    await pick(61_400)
    await pick(61_600)
    expect(errors).not.toHaveBeenCalled()
    picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    await pick(61_800)
    errors.mockClear()
    await pick(62_000)
    expect(errors).not.toHaveBeenCalled()
    expect(choices()?.[0]).toBe('fsa:tree')
    await coordinator.dispose()
  })

  it('keeps the only route usable after a burst and returns to silent cancellation after the window', async () => {
    const { coordinator, picker, choices, errors, open, settled, setNow } = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    picker.mockRejectedValue(new DOMException('Dismissed', 'AbortError'))
    for (const start of [0, 300, 600, 60_000]) {
      setNow(start)
      expect(coordinator.startDownload('fsa:tree')).toBe(true)
      setNow(start + 5)
      await settled()
      expect(choices()).toEqual(['fsa:tree'])
    }
    expect(errors).toHaveBeenCalledTimes(1)
    expect(errors.mock.calls[0]?.[0]).toMatchObject({
      reason: 'folder-not-selected', action: 'reselect-folder', choice: { choiceId: 'fsa:tree' },
    })
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it('does not combine immediate aborts from different files or drafts', async () => {
    const { coordinator, joined, file, dir, picker, errors, settled, setNow } = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    const other = makeFileEntry(5, 'other.bin', file.expectedSize)
    picker.mockRejectedValue(new DOMException('Dismissed', 'AbortError'))
    for (const entry of [file, file, other, other]) {
      expect(coordinator.startSingleFileDownload(entry, dir).kind).toBe('waiting-picker')
      await settled()
    }
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    setNow(500)
    expect(coordinator.startSingleFileDownload(other, dir).kind).toBe('waiting-picker')
    await settled()
    expect(errors).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it.each([
    { tree: 'complete', order: ['portable:zip', 'fsa:tree'] },
    { tree: 'unscanned', order: ['fsa:tree', 'portable:zip'] },
  ])('offers quick ZIP on the first immediate WebView abort without reordering a $tree selection', async ({ tree, order }) => {
    const { coordinator, joined, picker, choices, settled, errors, open, trace, setNow } = await setup(WEBVIEW)
    if (tree === 'unscanned') {
      vi.spyOn(joined, 'inspectSelection').mockResolvedValueOnce({
        kind: 'tree', suggestedName: 'Album', rootPath: ['Album'], knownFileCount: 0,
        knownDirectoryCount: 1, knownPathBytes: 5, knownBytes: 0n, complete: false,
      })
      coordinator.refreshOffers(joined)
      await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    }
    expect(choices()).toEqual(order)

    // A normal slow cancellation on an unverified WebView stays silent and keeps folder available.
    picker.mockRejectedValueOnce(new DOMException('User cancelled', 'AbortError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    setNow(200)
    await settled()
    expect(errors).not.toHaveBeenCalled()
    expect(choices()).toEqual(order)

    // Host dismissal and user cancellation can produce identical errors.
    setNow(0)
    picker.mockRejectedValueOnce(new DOMException('private detail', 'AbortError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    const rejectionSnapshots: Array<{ activation: unknown; pendingSaveRetryId: string | null }> = []
    const unsubscribe = coordinator.subscribe(() => {
      const snap = coordinator.getSnapshot()
      rejectionSnapshots.push({
        activation: snap.activation,
        pendingSaveRetryId: snap.pendingSaveRetryId,
      })
    })
    setNow(6)
    await settled()
    unsubscribe()

    expect(open).not.toHaveBeenCalled()
    expect(choices()).toEqual(order)
    expect(trace.some(event => event.payload.transition === 'capability_downgraded')).toBe(false)
    expect(JSON.stringify(trace)).not.toContain('private detail')

    const failure = mapReceiverFailure(errors.mock.calls[0]?.[0], String)
    assert(typeof failure !== 'string' && failure.kind === 'save-retry')
    expect(failure.reason).toBe('folder-not-selected')
    expect(failure.choice.choiceId).toBe('portable:zip')
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBe(failure.attemptId)
    // Releasing the activation and offering a retry must be observed together.
    expect(rejectionSnapshots).toEqual([
      { activation: null, pendingSaveRetryId: failure.attemptId },
    ])

    expect(coordinator.retrySave(failure.attemptId)).toBe(true)
    await settled()
    expect(open).toHaveBeenCalledWith(expect.objectContaining({
      backend: 'portable',
      task: expect.objectContaining({ artifact: expect.objectContaining({ kind: 'zip-archive' }) }),
    }))
    expect(picker).toHaveBeenCalledTimes(2)
    await coordinator.dispose()
  })

  it('keeps the first immediate abort silent after a WebView successfully opens a folder', async () => {
    const promoted = await setup(WEBVIEW)
    promoted.picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    expect(promoted.coordinator.startDownload('fsa:tree')).toBe(true)
    await promoted.settled()
    expect(promoted.choices()).toEqual(['fsa:tree', 'portable:zip'])
    promoted.errors.mockClear()

    promoted.setNow(0)
    promoted.picker.mockRejectedValueOnce(new DOMException('Cancelled', 'AbortError'))
    expect(promoted.coordinator.startDownload('fsa:tree')).toBe(true)
    promoted.setNow(4)
    await promoted.settled()
    expect(promoted.errors).not.toHaveBeenCalled()
    expect(promoted.choices()).toEqual(['fsa:tree', 'portable:zip'])
    await promoted.coordinator.dispose()
  })

  it.each(['not-supported', 'empty-handle-slow'] as const)(
    'downgrades FSA on deterministic %s and offers an explicit non-FSA alternative',
    async mode => {
      const { coordinator, picker, choices, settled, errors, open, trace, setNow } = await setup(DESKTOP_CHROME)
      if (mode === 'not-supported') {
        picker.mockRejectedValue(new DOMException('Unavailable', 'NotSupportedError'))
      } else {
        picker.mockImplementation(async () => {
          setNow(2_000)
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
      assert(typeof failure !== 'string' && failure.kind === 'save-retry')
      expect(failure.reason).toBe('folder-picker-unavailable')
      expect(failure.choice.choiceId).toBe('portable:zip')

      expect(coordinator.retrySave(failure.attemptId)).toBe(true)
      await settled()
      expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'portable' }))
      await coordinator.dispose()
    },
  )

  it('removes the only folder route for unsupported hosts but retains it on ambiguous WebView aborts', async () => {
    const syncCase = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    syncCase.picker.mockImplementation(() => { throw new DOMException('Unavailable', 'NotSupportedError') })
    expect(syncCase.choices()).toEqual(['fsa:tree'])
    expect(syncCase.coordinator.startDownload('fsa:tree')).toBe(false)
    expect(syncCase.coordinator.getSnapshot().activation).toBeNull()
    expect(syncCase.errors).toHaveBeenCalledWith(expect.any(SaveUnavailableError))
    const syncFailure = mapReceiverFailure(syncCase.errors.mock.calls[0]?.[0], String)
    expect(syncFailure).toEqual({
      kind: 'save-unavailable',
      reason: 'portable-limit-exceeded',
      trigger: 'folder-picker-unavailable',
    })
    expect(syncCase.coordinator.getSnapshot().offers).toMatchObject({
      kind: 'unavailable',
      reason: 'portable-limit-exceeded',
    })
    expect(syncCase.open).not.toHaveBeenCalled()
    await syncCase.coordinator.dispose()

    const webViewAbort = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    webViewAbort.picker.mockRejectedValue(new DOMException('Cancelled by host', 'AbortError'))
    expect(webViewAbort.coordinator.startDownload('fsa:tree')).toBe(true)
    webViewAbort.setNow(5)
    await webViewAbort.settled()
    const retry = webViewAbort.coordinator.getSnapshot().pendingSaveRetryId
    assert(retry !== null)
    expect(mapReceiverFailure(webViewAbort.errors.mock.calls[0]?.[0], String)).toMatchObject({
      kind: 'save-retry', attemptId: retry, reason: 'folder-not-selected', targetName: 'Album',
      action: 'reselect-folder', choice: { choiceId: 'fsa:tree' },
    })
    expect(webViewAbort.choices()).toEqual(['fsa:tree'])
    webViewAbort.picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    expect(webViewAbort.coordinator.retrySave(retry)).toBe(true)
    expect(webViewAbort.picker).toHaveBeenCalledTimes(2)
    await webViewAbort.settled()
    expect(webViewAbort.open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'fsa' }))
    await webViewAbort.coordinator.dispose()
  })

  it('handles single-file FSA rejections symmetrically without silent WebView failures or leaked sync aborts', async () => {
    const webView = await setup(WEBVIEW, PORTABLE_MAX_BYTES + 1n)
    webView.picker.mockRejectedValue(new DOMException('Host aborted', 'AbortError'))

    const asyncErrors: unknown[] = []
    expect(webView.coordinator.startSingleFileDownload(webView.file, webView.dir, {
      onAsyncError: err => { asyncErrors.push(err) },
    })).toEqual({ kind: 'waiting-picker' })
    webView.setNow(4)
    await webView.settled()

    expect(asyncErrors).toHaveLength(1)
    expect(asyncErrors[0]).toBeInstanceOf(SaveRetryError)
    expect(mapReceiverFailure(asyncErrors[0], String)).toMatchObject({
      kind: 'save-retry', reason: 'folder-not-selected', targetName: webView.file.name,
      action: 'reselect-folder', choice: { choiceId: 'fsa:file' },
    })
    expect(webView.errors).not.toHaveBeenCalled()
    await webView.coordinator.dispose()

    // Synchronous AbortError on an oversized desktop host stays a silent cancellation, never a raw error.
    const syncDesktopAbort = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    syncDesktopAbort.picker.mockImplementation(() => { throw new DOMException('Cancelled', 'AbortError') })
    const outcome = syncDesktopAbort.coordinator.startSingleFileDownload(syncDesktopAbort.file, syncDesktopAbort.dir)
    expect(outcome).toEqual({ kind: 'cancelled' })
    expect(outcomeFailure(outcome, String)).toBeNull()
    expect(syncDesktopAbort.errors).not.toHaveBeenCalled()
    await syncDesktopAbort.coordinator.dispose()
  })

  it('leaves the default alone for stale requests, ordinary cancellation, and oversized non-WebView immediate abort', async () => {
    const { coordinator, picker, choices, settled, errors, open, setNow } = await setup(DESKTOP_CHROME)
    const stale = deferred<FileSystemDirectoryHandle>()
    const current = deferred<FileSystemDirectoryHandle>()
    picker.mockReturnValueOnce(stale.promise).mockReturnValueOnce(current.promise)
    coordinator.startDownload('fsa:tree')
    coordinator.cancelActivation()
    coordinator.startDownload('fsa:tree')
    stale.reject(new DOMException('Unavailable', 'NotSupportedError'))
    setNow(2_000)
    current.reject(new DOMException('Cancelled', 'AbortError'))
    await settled()
    expect(choices()?.[0]).toBe('fsa:tree')
    expect(errors).not.toHaveBeenCalled()
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()

    const oversizedDesktop = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    oversizedDesktop.picker.mockRejectedValue(new DOMException('Cancelled', 'AbortError'))
    expect(oversizedDesktop.coordinator.startDownload('fsa:tree')).toBe(true)
    oversizedDesktop.setNow(3)
    await oversizedDesktop.settled()
    expect(oversizedDesktop.choices()).toEqual(['fsa:tree'])
    expect(oversizedDesktop.errors).not.toHaveBeenCalled()
    await oversizedDesktop.coordinator.dispose()
  })
})

describe('in-flight downloads across draft changes', () => {
  afterEach(() => vi.restoreAllMocks())

  it('reports a row download permission failure after an unrelated selection change', async () => {
    const { coordinator, joined, file, dir, picker, errors, open, settled } = await setup()
    const row = makeFileEntry(5, 'other.bin', PORTABLE_MAX_BYTES + 1n)
    const opening = deferred<void>()
    const pending = deferred<never>()
    picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    open.mockImplementationOnce(() => { opening.resolve(); return pending.promise })
    expect(coordinator.startSingleFileDownload(row, dir).kind).toBe('waiting-picker')
    await opening.promise
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    const denied = new DOMException('Denied', 'NotAllowedError')
    pending.reject(denied)
    await settled()
    expect(errors).toHaveBeenCalledWith(denied)
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    await coordinator.dispose()
  })

  it.each(['unsupported', 'quota'] as const)('owns shortcut recovery independently of draft changes after OPFS %s', async mode => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker: 'unavailable', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    })
    const { coordinator, joined, file, dir, errors, open, settled, choices } = await setup()
    const row = makeFileEntry(5, 'other.bin', PORTABLE_MAX_BYTES / 2n)
    const onAsyncError = vi.fn()
    const opening = deferred<void>()
    const pending = deferred<never>()
    open.mockImplementationOnce(() => { opening.resolve(); return pending.promise })
    expect(coordinator.startSingleFileDownload(row, dir, { onAsyncError }).kind).toBe('started')
    await opening.promise
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    const failure = new NativeOutputInitializationError(
      new DOMException('Open failed', mode === 'unsupported' ? 'NotSupportedError' : 'QuotaExceededError'),
    )
    pending.reject(failure)
    await settled()
    expect(errors).not.toHaveBeenCalled()
    expect(choices()?.[0]).toBe(mode === 'unsupported' ? 'portable:zip' : 'opfs:zip')
    if (mode === 'unsupported') {
      expect(onAsyncError).toHaveBeenCalledWith(failure)
      expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    } else {
      const retry = coordinator.getSnapshot().pendingSaveRetryId
      assert(retry !== null)
      expect(onAsyncError).toHaveBeenCalledWith(expect.objectContaining({
        attemptId: retry, cause: failure, choice: expect.objectContaining({ suggestedName: row.name }),
      }))
      joined.selection.set(file, dir.ancestry, true)
      coordinator.refreshOffers(joined)
      expect(coordinator.retrySave(retry)).toBe(true)
      await settled()
      expect(open.mock.calls[1]?.[0]).toMatchObject({
        backend: 'portable', task: { artifact: { singleFileId: row.idText } },
      })
      expect(coordinator.retrySave(retry)).toBe(false)
    }
    await coordinator.dispose()
  })

  it.each([100n, PORTABLE_MAX_BYTES + 1n])('reports the original target without a draft retry after a late unsupported picker (%s)', async bytes => {
    const { coordinator, joined, file, dir, picker, errors, open, settled, choices } = await setup(DESKTOP_CHROME, bytes)
    const pending = deferred<FileSystemDirectoryHandle>()
    picker.mockReturnValueOnce(pending.promise)
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    pending.reject(new DOMException('Unavailable', 'NotSupportedError'))
    await settled()
    expect(choices()).toEqual(bytes > PORTABLE_MAX_BYTES ? null : ['portable:zip'])
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    expect(mapReceiverFailure(errors.mock.calls[0]?.[0], String)).toEqual({
      kind: 'save-start-failed', targetName: 'Album', reason: 'folder-picker-unavailable',
    })
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it.each(['available', 'unavailable'] as const)('reports a late quota failure across A → B → A with picker %s', async directoryPicker => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker, opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    })
    const { coordinator, joined, file, dir, errors, open, settled } = await setup(DESKTOP_CHROME, PORTABLE_MAX_BYTES + 1n)
    const opening = deferred<void>()
    const pending = deferred<never>()
    open.mockImplementationOnce(() => { opening.resolve(); return pending.promise })
    expect(coordinator.startDownload('opfs:zip')).toBe(true)
    await opening.promise
    for (const selected of [false, true]) {
      joined.selection.set(file, dir.ancestry, selected)
      coordinator.refreshOffers(joined)
    }
    const cause = new DOMException('Full', 'QuotaExceededError')
    pending.reject(cause)
    await settled()
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    expect(errors).toHaveBeenCalledTimes(1)
    expect(errors.mock.calls[0]?.[0].cause).toBe(cause)
    expect(mapReceiverFailure(errors.mock.calls[0]?.[0], String)).toEqual({
      kind: 'save-start-failed', targetName: 'Album.zip', reason: 'resumable-storage-full',
    })
    await coordinator.dispose()
  })

  it('preserves retry on same-selection refresh and expires it on a new selection', async () => {
    const { coordinator, joined, file, dir, picker, open, settled } = await setup()
    picker.mockRejectedValueOnce(new DOMException('Unavailable', 'NotSupportedError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()
    const retry = coordinator.getSnapshot().pendingSaveRetryId
    assert(retry !== null)
    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    expect(coordinator.hasPendingSaveRetry(retry)).toBe(true)
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    expect(coordinator.retrySave(retry)).toBe(false)
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it('keeps the failure but revokes the action when a subscriber changes selection during publication', async () => {
    const { coordinator, joined, file, dir, picker, errors, settled, open } = await setup()
    let publishedId: string | null = null
    const unsubscribe = coordinator.subscribe(() => {
      const id = coordinator.getSnapshot().pendingSaveRetryId
      if (id === null || publishedId !== null) return
      publishedId = id
      joined.selection.set(file, dir.ancestry, false)
      coordinator.refreshOffers(joined)
    })
    picker.mockRejectedValueOnce(new DOMException('Unavailable', 'NotSupportedError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()
    unsubscribe()
    assert(publishedId !== null)
    expect(coordinator.retrySave(publishedId)).toBe(false)
    expect(errors.mock.calls[0]?.[0]).toMatchObject({
      name: 'SaveStartError', targetName: 'Album', reason: 'folder-picker-unavailable',
    })
    expect(open).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it('limits a shortcut folder retry to its file and its original share', async () => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    })
    const { coordinator, joined, file, dir, picker, open, settled } = await setup()
    const row = makeFileEntry(5, 'movie.mp4', PORTABLE_MAX_BYTES + 1n)
    const start = async () => {
      open.mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
      expect(coordinator.startSingleFileDownload(row, dir).kind).toBe('started')
      await settled()
      const retry = coordinator.getSnapshot().pendingSaveRetryId
      assert(retry !== null)
      return retry
    }
    const retry = await start()
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    expect(coordinator.retrySave(retry)).toBe(true)
    expect(picker).toHaveBeenCalledTimes(1)
    await settled()
    expect(open.mock.calls[1]?.[0]).toMatchObject({ backend: 'fsa', task: { artifact: { singleFileId: row.idText } } })
    const expired = await start()
    coordinator.suspendForNewShare()
    expect(coordinator.retrySave(expired)).toBe(false)
    expect(picker).toHaveBeenCalledTimes(1)
    await coordinator.dispose()
  })
})

describe('save retry lifecycle', () => {
  afterEach(() => vi.restoreAllMocks())

  it.each([
    { directoryPicker: 'unverified', userAgent: WEBVIEW, rounds: 1 },
    { directoryPicker: 'available', userAgent: DESKTOP_CHROME, rounds: 3 },
  ] as const)('reselects the original row after quota failures and $rounds immediate aborts ($directoryPicker)', async ({
    directoryPicker, userAgent, rounds,
  }) => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker, opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    })
    const { coordinator, picker, joined, file, dir, open, settled, setNow, errors } = await setup(userAgent, PORTABLE_MAX_BYTES + 1n)
    const source = { ...dir, path: ['2024'] }
    picker.mockRejectedValue(new DOMException('Dismissed', 'AbortError'))
    open.mockRejectedValue(new DOMException('Full', 'QuotaExceededError'))
    for (let i = 0; i < rounds; i++) {
      setNow(i * 500)
      expect(coordinator.startSingleFileDownload(file, source).kind).toBe('started')
      await settled()
      const switchMethod = coordinator.getSnapshot().pendingSaveRetryId
      assert(switchMethod !== null)
      expect(errors.mock.calls.at(-1)?.[0]).toMatchObject({
        attemptId: switchMethod, action: 'switch-method', choice: { choiceId: 'fsa:file' },
      })
      expect(coordinator.retrySave(switchMethod)).toBe(true)
      setNow(i * 500 + 4)
      await settled()
      if (i + 1 < rounds) expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    }
    const retry = coordinator.getSnapshot().pendingSaveRetryId
    assert(retry !== null)
    expect(errors).toHaveBeenCalledTimes(rounds + 1)
    expect(errors.mock.calls.at(-1)?.[0]).toMatchObject({
      attemptId: retry, action: 'reselect-folder', reason: 'folder-not-selected', choice: { choiceId: 'fsa:file' },
    })
    expect(coordinator.retrySave(retry)).toBe(true)
    expect(picker).toHaveBeenCalledTimes(rounds + 1)
    await settled()
    expect(open).toHaveBeenCalledTimes(rounds)
    const next = coordinator.getSnapshot().pendingSaveRetryId
    assert(next !== null)
    joined.selection.set(file, dir.ancestry, false)
    coordinator.refreshOffers(joined)
    picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    expect(coordinator.retrySave(retry)).toBe(false)
    expect(coordinator.retrySave(next)).toBe(true)
    expect(picker).toHaveBeenCalledTimes(rounds + 2)
    await settled()
    expect(open.mock.calls.at(-1)?.[0]).toMatchObject({
      backend: 'fsa', task: { artifact: { singleFileId: file.idText, singleFilePath: ['2024', file.name] } },
    })
    // A fresh download can use browser storage again after the user frees space.
    expect(coordinator.startSingleFileDownload(file, source).kind).toBe('started')
    await settled()
    expect(open.mock.calls.at(-1)?.[0].backend).toBe('opfs')
    await coordinator.dispose()
  })

  it.each([
    ['QuotaExceededError', 'resumable-storage-full'],
    ['NotSupportedError', 'resumable-storage-unavailable'],
  ])('reports the suggested ZIP failure (%s) and keeps manual folder saving available', async (name, reason) => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker: 'unverified', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    })
    // File contents fit; the ZIP would not. A failed workspace must not suggest an impossible retry.
    const { coordinator, picker, errors, open, settled, choices } = await setup(WEBVIEW, PORTABLE_MAX_BYTES - 1n)
    picker.mockRejectedValueOnce(new DOMException('Dismissed', 'AbortError'))
    open.mockRejectedValueOnce(new NativeOutputInitializationError(new DOMException('Failed', name)))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()
    const retry = coordinator.getSnapshot().pendingSaveRetryId
    assert(retry !== null)
    expect(coordinator.retrySave(retry)).toBe(true)
    await settled()
    expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'opfs' }))
    const reselect = coordinator.getSnapshot().pendingSaveRetryId
    assert(reselect !== null)
    expect(mapReceiverFailure(errors.mock.calls[1]?.[0], String)).toMatchObject({
      kind: 'save-retry', attemptId: reselect, targetName: 'Album.zip', reason,
      action: 'reselect-folder', choice: { choiceId: 'fsa:tree', suggestedName: 'Album' },
    })
    expect(choices()).toContain('fsa:tree')
    expect(picker).toHaveBeenCalledTimes(1)
    picker.mockResolvedValueOnce({ kind: 'directory' } as FileSystemDirectoryHandle)
    expect(coordinator.retrySave(retry)).toBe(false)
    expect(coordinator.retrySave(reselect)).toBe(true)
    expect(picker).toHaveBeenCalledTimes(2)
    await settled()
    expect(open.mock.calls[1]?.[0]).toMatchObject({
      backend: 'fsa', task: { artifact: { kind: 'directory-tree', name: 'Album' } },
    })
    await coordinator.dispose()
  })

  it('offers a quick ZIP only on explicit retry after the workspace proves unsupported', async () => {
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce({
      indexedDb: true, directoryPicker: 'unverified', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES,
    })
    const { coordinator, picker, errors, open, settled } = await setup(WEBVIEW)
    picker.mockRejectedValueOnce(new DOMException('Dismissed', 'AbortError'))
    open.mockRejectedValueOnce(new NativeOutputInitializationError(new DOMException('Unsupported', 'NotSupportedError')))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    await settled()
    const first = coordinator.getSnapshot().pendingSaveRetryId
    assert(first !== null)
    expect(coordinator.retrySave(first)).toBe(true)
    await settled()
    const second = coordinator.getSnapshot().pendingSaveRetryId
    assert(second !== null)
    expect(errors.mock.calls[1]?.[0]).toMatchObject({
      reason: 'resumable-storage-unavailable', choice: { choiceId: 'portable:zip' },
    })
    expect(open).toHaveBeenCalledTimes(1)
    expect(coordinator.retrySave(first)).toBe(false)
    expect(coordinator.retrySave(second)).toBe(true)
    await settled()
    expect(open.mock.calls[1]?.[0].backend).toBe('portable')
    expect(picker).toHaveBeenCalledTimes(1)
    await coordinator.dispose()
  })

  it('reports blocked retries instead of silently dropping alternative clicks', async () => {
    const { coordinator, picker, settled, errors, setNow } = await setup(WEBVIEW)
    picker.mockRejectedValue(new DOMException('Host aborted', 'AbortError'))
    expect(coordinator.startDownload('fsa:tree')).toBe(true)
    setNow(5)
    await settled()

    const failure = mapReceiverFailure(errors.mock.calls[0]?.[0], String)
    assert(typeof failure !== 'string' && failure.kind === 'save-retry')

    coordinator.setForegroundConnection({ kind: 'ended', reason: 'sender-stopped' })
    expect(coordinator.getSnapshot().pendingSaveRetryId).toBeNull()
    expect(coordinator.retrySave(failure.attemptId)).toBe(false)

    expect(errors).toHaveBeenCalledTimes(2)
    expect(errors.mock.calls[1]?.[0]).toBeInstanceOf(ReceiveBlockedError)
    expect((errors.mock.calls[1]?.[0] as ReceiveBlockedError).reason).toBe('shareEnded')
    await coordinator.dispose()
  })

  it('routes synchronous picker failures from an OPFS-quota retry to the caller onAsyncError handler', async () => {
    const file = makeFileEntry(2, 'movie.mp4', PORTABLE_MAX_BYTES + 1n)
    const dir: BrowseDirectory = Object.freeze({
      id: new Uint8Array(16).fill(3),
      idText: 'root-2',
      path: Object.freeze([]),
      ancestry: Object.freeze(['root-2']),
    })
    const joined = {
      descriptor: { shareInstanceId: 'share-2', syntheticRootId: 'root-2' },
      selection: new SelectionPolicy(true),
      inspectSelection: async () => ({
        kind: 'single-file' as const, file, sourcePath: [file.name], exactBytes: file.expectedSize,
      }),
    } as unknown as JoinedBrowserShare
    const picker = vi.fn<() => Promise<FileSystemDirectoryHandle>>()
      .mockImplementation(() => { throw new DOMException('Unavailable', 'NotSupportedError') })
    const globalErrors = vi.fn()
    const modalErrors: unknown[] = []
    vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
    const coordinator = new ReceiveCoordinator({
      windowPort: {
        ...createMockDownloadWindow().windowPort,
        indexedDB: { open: vi.fn() } as unknown as IDBFactory,
        navigator: {
          userAgent: DESKTOP_CHROME,
          storage: {
            getDirectory: async () => ({}) as FileSystemDirectoryHandle,
            estimate: async () => ({ quota: 0, usage: 0 }),
          } as unknown as StorageManager,
        },
        showDirectoryPicker: picker,
        Worker: undefined as unknown as typeof Worker,
      },
      currentJoinedShare: () => joined,
      onActionError: globalErrors,
    })
    // Probe with mocked OPFS support so the initial single-file route picks opfs:file and retries via fsa:file.
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce(Object.freeze({
      indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
    }))
    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')

    expect(coordinator.startSingleFileDownload(file, dir, {
      onAsyncError: err => { modalErrors.push(err) },
    })).toEqual({ kind: 'started' })
    await waitForSnapshot(coordinator, s => s.activation === null && s.offers?.kind === 'ready' && s.offers.primary.choiceId === 'fsa:file')

    expect(modalErrors).toHaveLength(1)
    const alternative = mapReceiverFailure(modalErrors[0], String)
    assert(typeof alternative !== 'string' && alternative.kind === 'save-retry')
    expect(alternative.choice.choiceId).toBe('fsa:file')

    expect(coordinator.retrySave(alternative.attemptId)).toBe(false)
    expect(modalErrors).toHaveLength(2)
    expect(mapReceiverFailure(modalErrors[1], String)).toEqual({
      kind: 'save-unavailable',
      reason: 'storage-full',
      trigger: 'folder-picker-unavailable',
    })
    expect(globalErrors).not.toHaveBeenCalled()
    await coordinator.dispose()
  })

  it.each([
    { label: 'desktop NotSupportedError', userAgent: DESKTOP_CHROME, directoryPicker: 'available' as const, rejectWith: () => new DOMException('Unavailable', 'NotSupportedError'), elapsedMs: 0 },
    { label: 'WebView immediate AbortError', userAgent: WEBVIEW, directoryPicker: 'unverified' as const, rejectWith: () => new DOMException('Host aborted', 'AbortError'), elapsedMs: 4 },
  ])('never bounces back to OPFS when FSA retry fails after OPFS quota with stale storage.estimate ($label)', async ({
    userAgent,
    directoryPicker,
    rejectWith,
    elapsedMs,
  }) => {
    let currentNow = 0
    const staleQuota = PORTABLE_MAX_BYTES * 4n
    const file = makeFileEntry(9, 'archive.iso', PORTABLE_MAX_BYTES + 1n)
    const joined = {
      descriptor: { shareInstanceId: 'share-stale', syntheticRootId: 'root-stale' },
      selection: new SelectionPolicy(true),
      inspectSelection: async () => ({
        kind: 'single-file' as const, file, sourcePath: [file.name], exactBytes: file.expectedSize,
      }),
    } as unknown as JoinedBrowserShare
    const picker = vi.fn<() => Promise<FileSystemDirectoryHandle>>().mockRejectedValueOnce(rejectWith())
    const errors: unknown[] = []
    vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
    const contract = await import('../../src/output/backends/contract')
    vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce(Object.freeze({
      indexedDb: true, directoryPicker, opfs: true, portable: true, availableStorageBytes: staleQuota,
    }))
    const coordinator = new ReceiveCoordinator({
      windowPort: {
        ...createMockDownloadWindow().windowPort,
        indexedDB: { open: vi.fn() } as unknown as IDBFactory,
        navigator: {
          userAgent,
          storage: {
            getDirectory: async () => ({}) as FileSystemDirectoryHandle,
            estimate: async () => ({ quota: Number(staleQuota), usage: 0 }),
          } as unknown as StorageManager,
        },
        showDirectoryPicker: picker,
        Worker: undefined as unknown as typeof Worker,
      },
      pickerClock: () => currentNow,
      currentJoinedShare: () => joined,
      onActionError: err => { errors.push(err) },
    })
    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')

    expect(coordinator.startDownload('opfs:file')).toBe(true)
    await waitForSnapshot(coordinator, s => s.activation === null && s.pendingSaveRetryId !== null)

    expect(errors).toHaveLength(1)
    const alternative = mapReceiverFailure(errors[0], String)
    assert(typeof alternative !== 'string' && alternative.kind === 'save-retry')
    expect(alternative.choice.choiceId).toBe('fsa:file')

    expect(coordinator.retrySave(alternative.attemptId)).toBe(true)
    currentNow = elapsedMs
    await waitForSnapshot(coordinator, s => s.activation === null)

    expect(errors).toHaveLength(2)
    const pending = coordinator.getSnapshot().pendingSaveRetryId
    if (directoryPicker === 'unverified') {
      assert(pending !== null)
      expect(mapReceiverFailure(errors[1], String)).toMatchObject({
        kind: 'save-retry', attemptId: pending, reason: 'folder-not-selected', targetName: file.name,
        action: 'reselect-folder', choice: { choiceId: 'fsa:file' },
      })
    } else {
      expect(pending).toBeNull()
      expect(mapReceiverFailure(errors[1], String)).toEqual({
        kind: 'save-unavailable', reason: 'storage-full', trigger: 'folder-picker-unavailable',
      })
    }
    await coordinator.dispose()
  })

})

describe('controller and preview save retry lifecycle', () => {
  afterEach(() => vi.restoreAllMocks())

  it('clears stale retries when the share ends and records intent on controller retries', async () => {
    const open = vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValue(new Error('stop at session boundary'))
    const rootDir: BrowseDirectory = Object.freeze({
      id: new Uint8Array(16).fill(2),
      idText: 'root-1',
      path: Object.freeze([]),
      ancestry: Object.freeze(['root-1']),
    })
    const entries = [makeFileEntry(1, 'a.txt', 10n), makeFileEntry(2, 'b.txt', 20n)]

    async function createController() {
      let currentNow = 0
      let emitConnection: ((snapshot: ReceiverConnectionSnapshot) => void) | undefined
      const picker = vi.fn<() => Promise<FileSystemDirectoryHandle>>()
        .mockRejectedValue(new DOMException('Host aborted', 'AbortError'))
      const intents: string[] = []
      const joined = {
        descriptor: { shareInstance: new Uint8Array(16).fill(1), shareInstanceId: 'share-1', syntheticRoot: rootDir.id, syntheticRootId: rootDir.idText },
        recoveryIdentity: 'share.recovery',
        protocolSessionId: 'session-1',
        protocolSessionIdentity: 'session-1',
        selection: new SelectionPolicy(true),
        replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
        rootDirectory: () => rootDir,
        page: async (directory: BrowseDirectory) => ({ directory, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries }),
        createBrowseSession: () => ({
          page: async (directory: BrowseDirectory) => ({ directory, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries }),
          peekCachedPage: () => undefined,
          cancel: vi.fn(),
        }),
        inspectSelection: async () => ({
          kind: 'tree' as const, suggestedName: 'Album', rootPath: ['Album'], knownFileCount: 2,
          knownBytes: 30n, complete: true,
          knownDirectoryCount: 0, knownPathBytes: 30,
        }),
        subscribeCatalogScanProgress: () => () => undefined,
        subscribePathActivity: () => () => undefined,
        subscribeConnection: (listener: (snapshot: ReceiverConnectionSnapshot) => void) => {
          emitConnection = listener
          listener({ kind: 'connected' })
          return () => undefined
        },
        subscribeProtocolGeneration: () => () => undefined,
        close: async () => undefined,
      } as unknown as JoinedBrowserShare
      const controller = new ReceiverController(
        { join: async () => joined } as unknown as BrowserReceiverGateway,
        {
          windowPort: {
            ...createMockDownloadWindow().windowPort,
            indexedDB: { open: vi.fn() } as unknown as IDBFactory,
            navigator: { userAgent: WEBVIEW },
            showDirectoryPicker: picker,
          },
          pickerClock: () => currentNow,
          trace: {
            current: (event: ReceiverTraceEvent) => {
              if (event.name === 'receiver_experience' && event.transition === 'intent') intents.push(event.action)
            },
          },
        },
      )
      controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/album' })
      await vi.waitFor(() => expect(controller.getSnapshot().output.offers?.kind).toBe('ready'))
      return {
        controller,
        intents,
        setNow: (ms: number) => { currentNow = ms },
        emitConnection: (snapshot: ReceiverConnectionSnapshot) => emitConnection?.(snapshot),
      }
    }

    // Ending the share clears the stale save-retry banner automatically.
    const endedCase = await createController()
    endedCase.controller.chooseArtifact('fsa:tree')
    endedCase.setNow(4)
    await vi.waitFor(() => {
      const error = endedCase.controller.getSnapshot().error
      expect(typeof error === 'object' && error?.kind === 'save-retry').toBe(true)
    })
    endedCase.emitConnection({ kind: 'ended', reason: 'sender-stopped' })
    expect(endedCase.controller.getSnapshot().error).toBeNull()
    await endedCase.controller.dispose()

    // On a connected share, clicking the controller retry records intent and launches the alternative.
    const retryCase = await createController()
    retryCase.controller.chooseArtifact('fsa:tree')
    retryCase.setNow(5)
    await vi.waitFor(() => {
      const error = retryCase.controller.getSnapshot().error
      expect(typeof error === 'object' && error?.kind === 'save-retry').toBe(true)
    })
    const failure = retryCase.controller.getSnapshot().error
    assert(typeof failure === 'object' && failure?.kind === 'save-retry')
    expect(retryCase.controller.retrySave(failure.attemptId)).toBe(true)
    expect(retryCase.controller.getSnapshot().error).toBeNull()
    expect(retryCase.intents).toContain('retry-save')
    // Duplicate clicks on a consumed attemptId are ignored without duplicating intent or launches.
    expect(retryCase.controller.retrySave(failure.attemptId)).toBe(false)
    await vi.waitFor(() => expect(open).toHaveBeenCalledWith(expect.objectContaining({ backend: 'portable' })))
    await retryCase.controller.dispose()
  })

  it('clears the share banner on synchronous retry cancellation and expires preview modal alternatives on share end or new downloads', async () => {
    const file = makeFileEntry(10, 'movie.mp4', PORTABLE_MAX_BYTES + 1n)
    const otherFile = makeFileEntry(11, 'small.txt', 128n)
    const rootDir: BrowseDirectory = Object.freeze({
      id: new Uint8Array(16).fill(5),
      idText: 'root-modal',
      path: Object.freeze([]),
      ancestry: Object.freeze(['root-modal']),
    })
    const entries = [file, otherFile]

    async function createOpfsController(pickerImpl: () => Promise<FileSystemDirectoryHandle>) {
      let emitConnection: ((snapshot: ReceiverConnectionSnapshot) => void) | undefined
      const picker = vi.fn<() => Promise<FileSystemDirectoryHandle>>().mockImplementation(pickerImpl)
      const intents: string[] = []
      const joined = {
        descriptor: { shareInstance: new Uint8Array(16).fill(6), shareInstanceId: 'share-modal', syntheticRoot: rootDir.id, syntheticRootId: rootDir.idText },
        recoveryIdentity: 'share.recovery',
        protocolSessionId: 'session-modal',
        protocolSessionIdentity: 'session-modal',
        selection: new SelectionPolicy(true),
        replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
        rootDirectory: () => rootDir,
        page: async (directory: BrowseDirectory) => ({ directory, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries }),
        createBrowseSession: () => ({
          page: async (directory: BrowseDirectory) => ({ directory, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries }),
          peekCachedPage: () => undefined,
          cancel: vi.fn(),
        }),
        inspectSelection: async () => ({
          kind: 'single-file' as const, file, sourcePath: [file.name], exactBytes: file.expectedSize,
        }),
        beginPreviewConnectivity: () => ({ close: vi.fn() }),
        preview: async () => ({
          current: {
            kind: 'video' as const, name: file.name, url: 'blob:video', mimeType: 'video/mp4',
            width: 1280, height: 720, durationSeconds: 10, keyframeSeconds: 0, decodeSeconds: 0,
          },
          seek: vi.fn(),
          close: async () => undefined,
        }),
        subscribeCatalogScanProgress: () => () => undefined,
        subscribePathActivity: () => () => undefined,
        subscribeConnection: (listener: (snapshot: ReceiverConnectionSnapshot) => void) => {
          emitConnection = listener
          listener({ kind: 'connected' })
          return () => undefined
        },
        subscribeProtocolGeneration: () => () => undefined,
        close: async () => undefined,
      } as unknown as JoinedBrowserShare
      const contract = await import('../../src/output/backends/contract')
      vi.spyOn(contract, 'probeBrowserOutputCapabilities').mockResolvedValueOnce(Object.freeze({
        indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: PORTABLE_MAX_BYTES * 4n,
      }))
      const controller = new ReceiverController(
        { join: async () => joined } as unknown as BrowserReceiverGateway,
        {
          windowPort: {
            ...createMockDownloadWindow().windowPort,
            indexedDB: { open: vi.fn() } as unknown as IDBFactory,
            navigator: {
              userAgent: DESKTOP_CHROME,
              storage: {
                getDirectory: async () => ({}) as FileSystemDirectoryHandle,
                estimate: async () => ({ quota: Number(PORTABLE_MAX_BYTES * 4n), usage: 0 }),
              } as unknown as StorageManager,
            },
            showDirectoryPicker: picker,
            Worker: undefined as unknown as typeof Worker,
          },
          trace: {
            current: (event: ReceiverTraceEvent) => {
              if (event.name === 'receiver_experience' && event.transition === 'intent') intents.push(event.action)
            },
          },
        },
      )
      controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/modal' })
      await vi.waitFor(() => expect(controller.getSnapshot().output.offers?.kind).toBe('ready'))
      return {
        controller,
        picker,
        intents,
        emitConnection: (snapshot: ReceiverConnectionSnapshot) => emitConnection?.(snapshot),
      }
    }

    // 1. Share-level retry encountering synchronous AbortError clears the old banner without downgrading FSA.
    vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
    const syncCancel = await createOpfsController(() => { throw new DOMException('Cancelled', 'AbortError') })
    syncCancel.controller.chooseArtifact('opfs:file')
    await vi.waitFor(() => {
      const error = syncCancel.controller.getSnapshot().error
      expect(typeof error === 'object' && error?.kind === 'save-retry').toBe(true)
    })
    const syncFailure = syncCancel.controller.getSnapshot().error
    assert(typeof syncFailure === 'object' && syncFailure?.kind === 'save-retry')
    expect(syncCancel.controller.retrySave(syncFailure.attemptId)).toBe(false)
    expect(syncCancel.controller.getSnapshot().error).toBeNull()
    expect(syncCancel.controller.getSnapshot().output.pendingSaveRetryId).toBeNull()
    expect(syncCancel.intents).toContain('retry-save')
    const offersAfterCancel = syncCancel.controller.getSnapshot().output.offers
    assert(offersAfterCancel?.kind === 'ready')
    expect([offersAfterCancel.primary, ...offersAfterCancel.alternatives].some(c => c.choiceId === 'fsa:file')).toBe(true)
    await syncCancel.controller.dispose()

    // 2. Preview modal save-retry stays routed to the modal on retry failure and expires on share end / new download.
    vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
    const previewRetry = await createOpfsController(() => { throw new DOMException('Unavailable', 'NotSupportedError') })
    previewRetry.controller.previewFile(file.idText)
    await vi.waitFor(() => expect(previewRetry.controller.getSnapshot().preview.state).toBe('video'))
    const modalFailures: unknown[] = []
    expect(previewRetry.controller.downloadPreviewedFile({
      onAsyncFailure: failure => { modalFailures.push(failure); return true },
    })).toEqual({ kind: 'started' })
    await vi.waitFor(() => expect(modalFailures).toHaveLength(1))
    const modalAlt = modalFailures[0]
    assert(typeof modalAlt === 'object' && modalAlt !== null && 'kind' in modalAlt && modalAlt.kind === 'save-retry' && 'attemptId' in modalAlt && typeof modalAlt.attemptId === 'string')
    expect(previewRetry.controller.presentation.browsing.getSnapshot().pendingSaveRetryId).toBe(modalAlt.attemptId)

    expect(previewRetry.controller.retrySave(modalAlt.attemptId)).toBe(false)
    expect(previewRetry.picker).toHaveBeenCalledTimes(1)
    expect(previewRetry.controller.getSnapshot().preview.state).toBe('video')
    expect(previewRetry.controller.getSnapshot().error).toBeNull()
    expect(modalFailures).toHaveLength(2)
    expect(modalFailures[1]).toEqual({
      kind: 'save-unavailable',
      reason: 'storage-full',
      trigger: 'folder-picker-unavailable',
    })
    await previewRetry.controller.dispose()

    // 3. Ending the share or starting another download immediately invalidates the browsing pendingSaveRetryId.
    vi.spyOn(sessions, 'openNewOutputSession').mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
    const previewEnded = await createOpfsController(() => new Promise(() => undefined))
    previewEnded.controller.previewFile(file.idText)
    await vi.waitFor(() => expect(previewEnded.controller.getSnapshot().preview.state).toBe('video'))
    const endedFailures: unknown[] = []
    previewEnded.controller.downloadPreviewedFile({
      onAsyncFailure: failure => { endedFailures.push(failure); return true },
    })
    await vi.waitFor(() => expect(endedFailures).toHaveLength(1))
    expect(previewEnded.controller.presentation.browsing.getSnapshot().pendingSaveRetryId).not.toBeNull()
    previewEnded.emitConnection({ kind: 'ended', reason: 'sender-stopped' })
    expect(previewEnded.controller.presentation.browsing.getSnapshot().pendingSaveRetryId).toBeNull()
    await previewEnded.controller.dispose()

    vi.spyOn(sessions, 'openNewOutputSession')
      .mockRejectedValueOnce(new DOMException('Full', 'QuotaExceededError'))
      .mockRejectedValueOnce(new Error('stop at session boundary'))
    const previewSuperseded = await createOpfsController(() => new Promise(() => undefined))
    previewSuperseded.controller.previewFile(file.idText)
    await vi.waitFor(() => expect(previewSuperseded.controller.getSnapshot().preview.state).toBe('video'))
    const supersededFailures: unknown[] = []
    previewSuperseded.controller.downloadPreviewedFile({
      onAsyncFailure: failure => { supersededFailures.push(failure); return true },
    })
    await vi.waitFor(() => expect(supersededFailures).toHaveLength(1))
    expect(previewSuperseded.controller.presentation.browsing.getSnapshot().pendingSaveRetryId).not.toBeNull()
    previewSuperseded.controller.downloadFile(otherFile.idText)
    expect(previewSuperseded.controller.presentation.browsing.getSnapshot().pendingSaveRetryId).toBeNull()
    await previewSuperseded.controller.dispose()
  })

  it('enforces 3-state directoryPicker transitions in BrowserCapabilityCache without redundant notifications', async () => {
    const traces: OutputTraceEvent[] = []
    const onStateChange = vi.fn()
    const controller = new AbortController()
    const cache = new BrowserCapabilityCache({
      windowPort: {
        ...createMockDownloadWindow().windowPort,
        indexedDB: { open: vi.fn() } as unknown as IDBFactory,
        navigator: { userAgent: WEBVIEW },
        showDirectoryPicker: async () => ({ kind: 'directory' }) as FileSystemDirectoryHandle,
      },
      signal: controller.signal,
      outputTrace: { current: event => { traces.push(event) } },
      isDisposed: () => false,
      onStateChange,
    })

    await cache.ensure()
    expect(cache.value?.directoryPicker).toBe('unverified')
    expect(onStateChange).toHaveBeenCalledTimes(1)
    traces.length = 0

    expect(cache.markDirectoryPickerSelected()).toBe(true)
    expect(cache.value?.directoryPicker).toBe('available')
    expect(onStateChange).toHaveBeenCalledTimes(2)

    // Already available: no-op without redundant UI updates.
    expect(cache.markDirectoryPickerSelected()).toBe(false)
    expect(onStateChange).toHaveBeenCalledTimes(2)

    expect(cache.markDirectoryPickerUnsupported()).toBe(true)
    expect(cache.value?.directoryPicker).toBe('unavailable')
    expect(onStateChange).toHaveBeenCalledTimes(3)
    expect(traces).toEqual([
      {
        eventName: 'output_reservation',
        payload: {
          backend: 'file_system_access',
          transition: 'capability_downgraded',
          error_class: 'not_supported',
        },
      },
    ])

    // Already unavailable: neither downgrade nor selection can mutate state again.
    expect(cache.markDirectoryPickerUnsupported()).toBe(false)
    expect(cache.markDirectoryPickerSelected()).toBe(false)
    expect(cache.value?.directoryPicker).toBe('unavailable')
    expect(onStateChange).toHaveBeenCalledTimes(3)
    expect(traces).toHaveLength(1)
  })
})
