import { afterEach, assert, describe, expect, it, vi } from 'vitest'
import type { BrowseDirectory, JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import { ReceiveCoordinator } from '../../src/application/receive/coordinator'
import { SaveUnavailableError } from '../../src/application/receive/single-file'
import type { CatalogEntry } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import * as outputContract from '../../src/output/backends/contract'
import type { BrowserOutputWindow } from '../../src/output/backends/contract'
import { encodeBase64Url } from '../../src/crypto/bytes'
import type { OutputTraceEvent } from '../../src/output/diagnostics'
import { NativeOutputInitializationError } from '../../src/output/native-object/errors'
import { ReceiveStore } from '../../src/output/store/database'
import type { ReceiveTaskRecord } from '../../src/output/store/types'
import type { TransferOutputSession } from '../../src/transfer/output-port'
import { initialReceiveState, transitionReceiveState } from '../../src/transfer/state'
import { mapReceiverFailure } from '../../src/ui/controller/failures'
import { createMemoryOPFSEnv, createMockDownloadWindow, MemoryReceiveStore } from '../output/opfs-fixture'
import {
  commitMockOutputFile,
  deferred,
  makeFileEntry,
  makeJobResult,
  singleFileSelectionKey,
  waitForSnapshot,
} from './receive-coordinator-fixture'

const MIB = 1024n * 1024n

function makeSingleFileShare(
  shareInstanceId: string,
  entry: Extract<CatalogEntry, { kind: 'file' }>,
): {
  readonly joined: JoinedBrowserShare
  readonly rootDir: BrowseDirectory
  readonly createTransferJob: ReturnType<typeof vi.fn>
} {
  const rootId = new Uint8Array(16).fill(9)
  const rootIdText = encodeBase64Url(rootId)
  const rootDir: BrowseDirectory = Object.freeze({
    id: rootId,
    idText: rootIdText,
    path: Object.freeze([]),
    ancestry: Object.freeze([rootIdText]),
  })
  const selection = new SelectionPolicy(false)
  selection.set(entry, rootDir.ancestry, true)
  const createTransferJob = vi.fn((output: TransferOutputSession) => ({
    pause: vi.fn(),
    stop: vi.fn(),
    detach: vi.fn(),
    run: async () => {
      await commitMockOutputFile(output, entry)
      return makeJobResult('completed', entry.expectedSize)
    },
  }))
  const joined: JoinedBrowserShare = {
    descriptor: {
      shareInstanceId,
      syntheticRootId: rootIdText,
      rootMode: 'single-file',
      rootEntries: [entry],
      singleFile: entry,
    },
    selection,
    inspectSelection: async () => Object.freeze({
      kind: 'single-file' as const,
      file: entry,
      sourcePath: [entry.name],
      exactBytes: entry.expectedSize,
    }),
    beginDownloadConnectivity: () => ({ routes: [], close: vi.fn() }),
    subscribeConnection: () => () => undefined,
    createTransferJob,
  } as unknown as JoinedBrowserShare
  return { joined, rootDir, createTransferJob }
}

function makeCoordinatorFixture(input: Readonly<{
  file: Extract<CatalogEntry, { kind: 'file' }>
  openError: unknown
  availableStorageBytes?: bigint
  estimatedFreeBytes?: () => bigint
  preferredPackaging?: outputContract.BrowserOutputCapabilities['preferredPackaging']
}>) {
  vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
    indexedDb: true,
    directoryPicker: 'unavailable',
    opfs: true,
    portable: true,
    ...(input.preferredPackaging === undefined ? {} : { preferredPackaging: input.preferredPackaging }),
    availableStorageBytes: input.availableStorageBytes ?? 200n * MIB,
  }))
  const freeBytes = input.estimatedFreeBytes ?? (() => input.availableStorageBytes ?? 200n * MIB)
  vi.spyOn(outputContract, 'estimateAvailableStorageBytes').mockImplementation(async () => freeBytes())

  const store = new MemoryReceiveStore()
  vi.spyOn(ReceiveStore, 'open').mockResolvedValue(
    Object.assign(store, { close: vi.fn() }) as unknown as ReceiveStore,
  )
  const { env } = createMemoryOPFSEnv()
  const { windowPort: baseWin } = createMockDownloadWindow()
  const windowPort: BrowserOutputWindow = {
    ...baseWin,
    indexedDB: { open: vi.fn() } as unknown as IDBFactory,
    navigator: {
      storage: {
        estimate: vi.fn(async () => ({ quota: Number(freeBytes()), usage: 0 })),
      } as unknown as StorageManager,
    },
  }
  const { joined, rootDir, createTransferJob } = makeSingleFileShare('share-opfs-open', input.file)
  const traces: OutputTraceEvent[] = []
  const errors: unknown[] = []
  const nextError = deferred<unknown>()
  const coordinator = new ReceiveCoordinator({
    windowPort,
    opfsEnv: {
      ...env,
      openNativeObject: async () => { throw input.openError },
    },
    outputTrace: { current: event => { traces.push(event) } },
    currentJoinedShare: () => joined,
    onActionError: error => {
      errors.push(error)
      nextError.resolve(error)
    },
  })
  return { coordinator, joined, rootDir, createTransferJob, store, traces, errors, nextError }
}

describe('OPFS open failure reconciliation and quota failure presentation', () => {
  afterEach(() => vi.restoreAllMocks())

  it('maps wrapped and native QuotaExceeded errors to localized storage-full failures', () => {
    const wrapped = new NativeOutputInitializationError(new DOMException('full', 'QuotaExceededError'))
    const firefox = new NativeOutputInitializationError(new DOMException('full', 'NS_ERROR_DOM_QUOTA_REACHED'))
    const raw = new DOMException('full', 'QuotaExceededError')

    expect(mapReceiverFailure(wrapped, () => 'detail')).toEqual({ kind: 'save-unavailable', reason: 'storage-full' })
    expect(mapReceiverFailure(firefox, () => 'detail')).toEqual({ kind: 'save-unavailable', reason: 'storage-full' })
    expect(mapReceiverFailure(raw, () => 'detail')).toEqual({ kind: 'save-unavailable', reason: 'storage-full' })
  })

  it('downgrades OPFS and replans to portable without silently switching when worker open fails with NotSupportedError', async () => {
    const file = makeFileEntry(1, 'archive.bin', 24n * MIB)
    const unsupported = new NativeOutputInitializationError(
      new DOMException('Origin Private File System sync access is asynchronous', 'NotSupportedError'),
    )
    const { coordinator, joined, createTransferJob, traces, nextError } = makeCoordinatorFixture({
      file,
      openError: unsupported,
    })

    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    expect(coordinator.getSnapshot().offers).toMatchObject({ kind: 'ready', primary: { backend: 'opfs' } })

    expect(coordinator.startDownload('opfs:file')).toBe(true)
    expect(await nextError.promise).toBe(unsupported)
    expect(coordinator.getSnapshot().offers).toMatchObject({
      kind: 'ready',
      primary: { choiceId: 'portable:file', backend: 'portable' },
    })
    expect(createTransferJob).not.toHaveBeenCalled()
    expect(traces).toContainEqual({
      eventName: 'output_reservation',
      payload: {
        backend: 'origin_private',
        transition: 'capability_downgraded',
        error_class: 'not_supported',
      },
    })

    // User's explicit retry now succeeds via the replanned portable offer.
    expect(coordinator.startDownload('portable:file')).toBe(true)
    await waitForSnapshot(coordinator, s => s.lifecycle?.kind === 'download-started')
    expect(createTransferJob).toHaveBeenCalledTimes(1)

    await coordinator.dispose()
  })

  it('surfaces SaveUnavailableError(portable-limit-exceeded) after NotSupportedError downgrade on >64 MiB selection without FSA', async () => {
    const file = makeFileEntry(2, 'movie.mp4', 80n * MIB)
    const unsupported = new NativeOutputInitializationError(
      new DOMException('Origin Private File System sync access is asynchronous', 'NotSupportedError'),
    )
    const { coordinator, joined, nextError } = makeCoordinatorFixture({
      file,
      openError: unsupported,
    })

    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    expect(coordinator.startDownload('opfs:file')).toBe(true)

    const reported = await nextError.promise
    expect(reported).toBeInstanceOf(SaveUnavailableError)
    expect((reported as SaveUnavailableError).reason).toBe('portable-limit-exceeded')
    expect(coordinator.getSnapshot().offers).toMatchObject({
      kind: 'unavailable',
      reason: 'portable-limit-exceeded',
    })

    await coordinator.dispose()
  })

  it('publishes shortcuts and draft offers from the same quota even when storage changes during inspection', async () => {
    const file = makeFileEntry(10, 'demo.apk', 80n * MIB)
    let free = file.expectedSize
    const { coordinator, joined } = makeCoordinatorFixture({
      file, openError: undefined, preferredPackaging: 'apk-zip',
      availableStorageBytes: free, estimatedFreeBytes: () => free,
    })
    const inspection = deferred<void>()
    const inspect = joined.inspectSelection.bind(joined)
    vi.spyOn(joined, 'inspectSelection').mockImplementationOnce(async (...args) => {
      await inspection.promise
      return inspect(...args)
    })
    const mismatched: string[] = []
    const unsubscribe = coordinator.subscribe(() => {
      const { offers, shortcutArchive } = coordinator.getSnapshot()
      if (offers?.kind !== 'ready') return
      const shortcut = shortcutArchive?.(file.name, file.expectedSize)
      if (offers.primary.suggestedName !== (shortcut?.label.name ?? file.name)) mismatched.push(offers.primary.choiceId)
    })
    try {
      coordinator.warmCapabilities()
      await waitForSnapshot(coordinator, s => s.capabilitiesState === 'ready')
      free = 128n * MIB
      coordinator.refreshOffers(joined)
      await waitForSnapshot(coordinator, s => s.shortcutArchive?.(file.name, file.expectedSize) != null)
      inspection.resolve()
      const ready = await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
      expect(ready.offers).toMatchObject({ primary: { choiceId: 'opfs:zip' } })

      free = file.expectedSize
      coordinator.warmCapabilities()
      await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready' && s.offers.primary.choiceId === 'opfs:file')
      expect(mismatched).toEqual([])
    } finally {
      unsubscribe()
      await coordinator.dispose()
    }
  })

  it('replans a shortcut from its source size even when the ZIP and current draft both exceed the portable limit', async () => {
    const apk = makeFileEntry(5, 'app.apk', outputContract.PORTABLE_MAX_BYTES)
    const unsupported = new NativeOutputInitializationError(new DOMException('unsupported', 'NotSupportedError'))
    const { coordinator, joined, rootDir, nextError, createTransferJob } = makeCoordinatorFixture({
      file: makeFileEntry(6, 'movie.mp4', 80n * MIB),
      openError: unsupported,
      preferredPackaging: 'apk-zip',
    })
    try {
      coordinator.refreshOffers(joined)
      const before = await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
      expect(before.shortcutArchive?.(apk.name, apk.expectedSize)?.label.name).toBe('app.zip')
      expect(coordinator.startSingleFileDownload(apk, rootDir).kind).toBe('started')
      expect(await nextError.promise).toBe(unsupported)
      const after = coordinator.getSnapshot()
      expect(after.offers).toMatchObject({ kind: 'unavailable', reason: 'portable-limit-exceeded' })
      expect(after.shortcutArchive?.(apk.name, apk.expectedSize)).toBeNull()
      expect(createTransferJob).not.toHaveBeenCalled()
    } finally {
      await coordinator.dispose()
    }
  })

  it('keeps shortcut packaging and persisted download identity consistent on portable retry', async () => {
    const file = makeFileEntry(7, 'demo.apk', 24n * MIB)
    const unsupported = new NativeOutputInitializationError(new DOMException('unsupported', 'NotSupportedError'))
    const { coordinator, joined, rootDir, store, nextError } = makeCoordinatorFixture({
      file, openError: unsupported, preferredPackaging: 'apk-zip',
    })
    try {
      coordinator.refreshOffers(joined)
      await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
      expect(coordinator.startSingleFileDownload(file, rootDir).kind).toBe('started')
      expect(await nextError.promise).toBe(unsupported)
      const archive = coordinator.getSnapshot().shortcutArchive?.(file.name, file.expectedSize)?.label
      expect(archive).toEqual({ kind: 'apk-zip', name: 'demo.zip' })
      expect(coordinator.startSingleFileDownload(file, rootDir, {
        display: { objectLabel: file.name, createdAtMilliseconds: 1234 },
      }).kind).toBe('started')
      const saved = await waitForSnapshot(coordinator, s => s.lifecycle?.kind === 'download-started')
      expect(saved.display?.objectLabel).toEqual(archive)
      expect(store.tasks.get(saved.lifecycle!.taskId)).toMatchObject({
        display: { objectLabel: archive, createdAtMilliseconds: 1234 },
        lifecycle: { fileName: archive!.name },
        artifact: { singleFileId: file.idText, singleFilePath: [file.name] },
      })
    } finally {
      await coordinator.dispose()
    }
  })

  it.each(['UnknownError', 'QuotaExceededError'])(
    'allows an explicit portable ZIP retry after %s without disabling OPFS or changing format',
    async name => {
      const file = makeFileEntry(8, 'demo.apk', 24n * MIB)
      const openError = new NativeOutputInitializationError(new DOMException('open failed', name))
      const { coordinator, joined, createTransferJob, nextError, store } = makeCoordinatorFixture({
        file, openError, preferredPackaging: 'apk-zip',
      })
      try {
        coordinator.refreshOffers(joined)
        await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
        expect(coordinator.startDownload('opfs:zip')).toBe(true)
        const reported = await nextError.promise
        expect(createTransferJob).not.toHaveBeenCalled()
        expect(coordinator.getSnapshot().offers).toMatchObject({
          kind: 'ready', primary: { choiceId: 'opfs:zip' },
          alternatives: expect.arrayContaining([expect.objectContaining({ choiceId: 'portable:zip' })]),
        })
        if (name === 'QuotaExceededError') {
          const failure = mapReceiverFailure(reported, String)
          assert(typeof failure !== 'string' && failure.kind === 'save-alternative')
          expect(failure.reason).toBe('resumable-storage-full')
          expect(failure.choice.choiceId).toBe('portable:zip')
          expect(coordinator.retrySaveAlternative(failure.attemptId)).toBe(true)
        } else {
          expect(reported).toBe(openError)
          expect(coordinator.startDownload('portable:zip')).toBe(true)
        }
        const saved = await waitForSnapshot(coordinator, s => s.lifecycle?.kind === 'download-started')
        expect(store.tasks.get(saved.lifecycle!.taskId)).toMatchObject({
          backend: 'portable', artifact: { name: 'demo.zip', singleFileId: file.idText },
          lifecycle: { kind: 'download-started', retained: false },
        })
      } finally {
        await coordinator.dispose()
      }
    },
  )

  it('keeps OPFS enabled when worker open fails with ambiguous UnknownError', async () => {
    const file = makeFileEntry(3, 'video.mp4', 24n * MIB)
    const transient = new NativeOutputInitializationError(
      new DOMException('transient I/O error', 'UnknownError'),
    )
    const { coordinator, joined, traces, nextError } = makeCoordinatorFixture({
      file,
      openError: transient,
    })

    coordinator.refreshOffers(joined)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready')
    expect(coordinator.startDownload('opfs:file')).toBe(true)
    expect(await nextError.promise).toBe(transient)

    expect(coordinator.getSnapshot().offers).toMatchObject({ kind: 'ready', primary: { backend: 'opfs' } })
    expect(traces.some(event => event.payload.transition === 'capability_downgraded')).toBe(false)

    await coordinator.dispose()
  })

  it('refreshes OPFS storage estimate when continuing a paused OPFS task fails with QuotaExceededError', async () => {
    const file = makeFileEntry(4, 'backup.tar', 80n * MIB)
    const quotaError = new NativeOutputInitializationError(new DOMException('Origin full', 'QuotaExceededError'))
    let free = 200n * MIB
    const { coordinator, joined, rootDir, store, nextError } = makeCoordinatorFixture({
      file,
      openError: quotaError,
      availableStorageBytes: 200n * MIB,
      estimatedFreeBytes: () => free,
    })
    const { spec, key } = singleFileSelectionKey('share-opfs-open', rootDir.idText, file, rootDir)
    const taskId = 'paused-opfs-quota'
    const record: ReceiveTaskRecord = {
      taskId,
      shareInstance: 'share-opfs-open',
      selectionKey: key,
      selection: spec,
      artifact: {
        kind: 'original-file',
        name: file.name,
        rootPath: [],
        singleFileId: file.idText,
        singleFilePath: [file.name],
        singleFileSize: file.expectedSize,
      },
      backend: 'opfs',
      lifecycle: transitionReceiveState(initialReceiveState(taskId, 1_000), {
        kind: 'paused',
        reason: 'user',
        completedFiles: 0n,
        completedBytes: 0n,
        retainedBytes: 4n,
      }, 1_000),
      target: {
        kind: 'opfs',
        objectName: `${taskId}.part`,
        fileName: file.name,
        isZip: false,
        allocatedLength: 4n,
      },
      updatedAt: 1_000,
    }
    await store.putTask(record)

    coordinator.refreshOffers(joined)
    await coordinator.loadRetained()
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'ready' && s.retained.tasks.length === 1)

    free = 10n * MIB
    coordinator.performRetainedAction(coordinator.getSnapshot().retained.tasks[0]!, 'continue')
    expect(await nextError.promise).toBe(quotaError)
    await waitForSnapshot(coordinator, s => s.offers?.kind === 'unavailable')
    expect(coordinator.getSnapshot().offers).toMatchObject({ kind: 'unavailable', reason: 'storage-full' })

    await coordinator.dispose()
  })
})
