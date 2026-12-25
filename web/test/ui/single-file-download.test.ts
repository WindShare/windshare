import { afterEach, describe, expect, it, vi } from 'vitest'
import type { BrowseDirectory, BrowserReceiverGateway, BrowseSession, JoinedBrowserShare } from '../../src/application/browser-share/gateway'
import type { ReceiveWindowPort } from '../../src/application/receive/coordinator'
import type { CatalogEntry } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import * as outputContract from '../../src/output/backends/contract'
import type { ReceiverConnectionSnapshot } from '../../src/receiver/connection-state'
import type { TransferOutputSession } from '../../src/transfer/output-port'
import { ReceiverController } from '../../src/ui/controller'
import { reconcileReceiveBannerError } from '../../src/ui/controller-state'
import type { ReceiverFailure } from '../../src/ui/model'
import { presentSavingActions } from '../../src/ui/saving'
import {
  singleFileDownloadState,
  type SingleFileDownloadReadiness,
} from '../../src/ui/share-content/single-file-admission'
import { commitMockOutputFile } from '../application/receive-coordinator-fixture'
import { createMockDownloadWindow } from '../output/opfs-fixture'
import { entry, identity, identityText, rootDirectory, waitForController } from './v2-preview-fixture'

const MIB = 1024n * 1024n

function makeReadiness(
  overrides: Partial<SingleFileDownloadReadiness> = {},
): SingleFileDownloadReadiness {
  return {
    startAdmission: { allowed: true, reason: null, canReleaseCurrent: false, localChoice: null },
    capabilitiesState: 'ready',
    activeSingleFileId: null,
    language: 'en',
    ...overrides,
  }
}

function makeBrowseShare(
  entries: readonly CatalogEntry[],
  options: Readonly<{ automaticPhotoPreview?: JoinedBrowserShare['automaticPhotoPreview'] }> = {},
): JoinedBrowserShare {
  return {
    descriptor: {
      shareInstance: identity(7), shareInstanceId: identityText(7),
      syntheticRoot: identity(1), syntheticRootId: identityText(1),
    },
    recoveryIdentity: 'share.recovery',
    protocolSessionId: identityText(8),
    protocolSessionIdentity: identityText(8),
    selection: new SelectionPolicy(true),
    replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
    rootDirectory: () => rootDirectory,
    page: async (directory: BrowseDirectory) => ({
      directory, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries,
    }),
    createBrowseSession(this: Pick<BrowseSession, 'page'>) {
      return {
        page: (directory: BrowseDirectory, pageIndex: number, options?: { readonly signal?: AbortSignal; readonly explicitRetry?: boolean }) =>
          this.page(directory, pageIndex, options),
        peekCachedPage: () => undefined,
        cancel: () => undefined,
      }
    },
    inspectSelection: async () => ({
      kind: 'tree' as const, suggestedName: 'Album', rootPath: [], knownFileCount: entries.length,
      knownBytes: 100n, complete: true,
      knownDirectoryCount: 0, knownPathBytes: entries.reduce((bytes, entry) => bytes + entry.name.length, 0),
    }),
    subscribeCatalogScanProgress: () => () => undefined,
    subscribePathActivity: () => () => undefined,
    subscribeConnection: (listener: (value: { kind: 'connected' }) => void) => { listener({ kind: 'connected' }); return () => undefined },
    subscribeProtocolGeneration: () => () => undefined,
    beginPreviewConnectivity: () => ({ routes: [], close: vi.fn() }),
    beginDownloadConnectivity: () => ({ routes: [], close: vi.fn() }),
    ...(options.automaticPhotoPreview === undefined ? {} : { automaticPhotoPreview: options.automaticPhotoPreview }),
    createTransferJob: (output: TransferOutputSession) => ({
      pause: vi.fn(),
      stop: vi.fn(),
      detach: vi.fn(),
      run: async () => {
        const target = entries.find(item => item.kind === 'file') ?? entry
        await commitMockOutputFile(output, target)
        return {
          status: 'completed' as const,
          completedFiles: 1n, completedBytes: 16n,
          discoveredFiles: 1n, discoveredBytes: 16n, discoveryComplete: true,
          failedFiles: 0n, failedDirectories: 0n,
        }
      },
    }),
    close: async () => undefined,
  } as unknown as JoinedBrowserShare
}

describe('singleFileDownloadState', () => {
  it('marks the active file as downloading with highest precedence over admission and probing gates', () => {
    const state = singleFileDownloadState('file-a', makeReadiness({
      activeSingleFileId: 'file-a',
      startAdmission: { allowed: false, reason: 'downloading', canReleaseCurrent: false, localChoice: null },
      capabilitiesState: 'probing',
    }))
    expect(state.downloading).toBe(true)
    expect(state.disabledReason).not.toBeNull()
  })

  it('disables non-active files when startAdmission blocks new downloads', () => {
    const state = singleFileDownloadState('file-b', makeReadiness({
      activeSingleFileId: 'file-a',
      startAdmission: { allowed: false, reason: 'downloading', canReleaseCurrent: false, localChoice: null },
      capabilitiesState: 'failed',
    }))
    expect(state.downloading).toBe(false)
    expect(state.disabledReason).not.toBeNull()
  })

  it('disables files while capabilities are probing, but keeps failed capabilities clickable for retry', () => {
    const probing = singleFileDownloadState('file-a', makeReadiness({
      capabilitiesState: 'probing',
    }))
    expect(probing.downloading).toBe(false)
    expect(probing.disabledReason).not.toBeNull()

    const failed = singleFileDownloadState('file-a', makeReadiness({
      capabilitiesState: 'failed',
    }))
    expect(failed).toEqual({ downloading: false, disabledReason: null })
  })

  it('allows immediate single-file downloads when ready and admitted', () => {
    expect(singleFileDownloadState('file-a', makeReadiness())).toEqual({
      downloading: false,
      disabledReason: null,
    })
  })
})

describe('ReceiverController.downloadFile', () => {
  afterEach(() => vi.restoreAllMocks())

  it('guards non-file targets, publishes synchronous failures, clears stale errors on retry, and settles downloads', async () => {
    vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
      indexedDb: false, directoryPicker: 'unavailable', opfs: false, portable: true, availableStorageBytes: null,
    }))
    const { windowPort, downloads } = createMockDownloadWindow()
    const smallFile: Extract<CatalogEntry, { kind: 'file' }> = {
      ...entry, id: identity(2), idText: identityText(2), name: 'notes.txt', expectedSize: 16n,
    }
    const hugeFile: Extract<CatalogEntry, { kind: 'file' }> = {
      ...entry, id: identity(3), idText: identityText(3), name: 'huge.bin', expectedSize: 80n * MIB,
    }
    const subDir: Extract<CatalogEntry, { kind: 'directory' }> = {
      kind: 'directory', id: identity(4), idText: identityText(4), name: 'Photos',
    }
    const joined = makeBrowseShare([smallFile, hugeFile, subDir])
    const controller = new ReceiverController(
      { join: async () => joined } as unknown as BrowserReceiverGateway,
      { windowPort: windowPort as unknown as ReceiveWindowPort },
    )
    controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/share' })
    await waitForController(controller, s => s.output.capabilitiesState === 'ready' && s.rows.length === 3)

    expect(controller.downloadFile('missing-id')).toEqual({ kind: 'blocked', reason: 'actionUnavailable' })
    expect(controller.downloadFile(subDir.idText)).toEqual({ kind: 'blocked', reason: 'actionUnavailable' })
    expect(controller.getSnapshot().error).toBeNull()

    const unavailable = controller.downloadFile(hugeFile.idText)
    expect(unavailable.kind).toBe('unavailable')
    expect(controller.getSnapshot().error).toEqual({ kind: 'save-unavailable', reason: 'portable-limit-exceeded' })

    // A fresh valid click clears the prior banner error and completes the transfer.
    expect(controller.downloadFile(smallFile.idText)).toEqual({ kind: 'started' })
    expect(controller.getSnapshot().error).toBeNull()
    await waitForController(controller, s => s.output.activeTaskId === null && s.output.lifecycle?.kind === 'download-started')
    expect(downloads).toHaveLength(1)
    expect(downloads[0]!.fileName).toBe('notes.txt')

    await controller.dispose()
    expect(controller.downloadFile(smallFile.idText)).toEqual({ kind: 'blocked', reason: 'actionUnavailable' })
  })

  it('yields pending automatic photo speculation when starting a single-file download', async () => {
    vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
      indexedDb: false, directoryPicker: 'unavailable', opfs: false, portable: true, availableStorageBytes: null,
    }))
    const { windowPort, downloads } = createMockDownloadWindow()
    let autoSignal: AbortSignal | undefined
    const joined = makeBrowseShare([entry], {
      automaticPhotoPreview: (_target, _conn, signal) => {
        autoSignal = signal
        return new Promise(() => undefined)
      },
    })
    const controller = new ReceiverController(
      { join: async () => joined } as unknown as BrowserReceiverGateway,
      { windowPort: windowPort as unknown as ReceiveWindowPort },
    )
    controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/share' })
    await waitForController(controller, s => s.output.capabilitiesState === 'ready' && s.preview.state === 'loading')

    expect(controller.downloadFile(entry.idText)).toEqual({ kind: 'started' })
    expect(autoSignal?.aborted).toBe(true)
    expect(controller.getSnapshot().preview.state).toBe('idle')
    await waitForController(controller, s => s.output.activeTaskId === null && s.output.lifecycle?.kind === 'download-started')
    expect(downloads).toHaveLength(1)

    await controller.dispose()
  })

  it('blocks folder/file pickers on ended or unavailable connections while keeping local photo and preview image saves', async () => {
    vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
      indexedDb: true, directoryPicker: 'available', opfs: true, portable: true, availableStorageBytes: 64n * 1024n * 1024n,
    }))
    const picker = vi.fn(() => new Promise<FileSystemDirectoryHandle>(() => undefined))
    const { windowPort: baseWin, downloads } = createMockDownloadWindow()
    const windowPort = {
      ...baseWin,
      indexedDB: { open: vi.fn() } as unknown as IDBFactory,
      showDirectoryPicker: picker,
    }
    const photoBlob = new Blob([Uint8Array.of(1, 2, 3, 4)], { type: 'image/png' })
    let emitConnection: ((snapshot: ReceiverConnectionSnapshot) => void) | undefined
    let transferStarts = 0

    // 1. Folder share: ended/unavailable blocks tree picker & row downloads, while loaded preview image still saves locally.
    const fileA: Extract<CatalogEntry, { kind: 'file' }> = { ...entry, id: identity(11), idText: identityText(11), name: 'pic.png', expectedSize: 16n }
    const fileB: Extract<CatalogEntry, { kind: 'file' }> = { ...entry, id: identity(12), idText: identityText(12), name: 'doc.pdf', expectedSize: 16n }
    const folderShare = {
      ...makeBrowseShare([fileA, fileB]),
      subscribeConnection: (listener: (value: ReceiverConnectionSnapshot) => void) => {
        emitConnection = listener
        listener({ kind: 'connected' })
        return () => undefined
      },
      preview: async () => ({
        current: { kind: 'image' as const, name: fileA.name, url: 'blob:img', mimeType: 'image/png', width: 10, height: 10 },
        imageBlob: photoBlob,
        seek: async () => { throw new Error('unused') },
        close: async () => undefined,
      }),
      beginDownloadConnectivity: () => { transferStarts += 1; return { routes: [], close: vi.fn() } },
    } as unknown as JoinedBrowserShare

    const folderController = new ReceiverController(
      { join: async () => folderShare } as unknown as BrowserReceiverGateway,
      { windowPort: windowPort as unknown as ReceiveWindowPort },
    )
    folderController.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/folder' })
    await waitForController(folderController, s => s.output.offers?.kind === 'ready' && s.rows.length === 2)
    folderController.previewFile(fileA.idText)
    await waitForController(folderController, s => s.preview.state === 'image')

    emitConnection?.({ kind: 'unavailable', reason: 'protocol-failed' })
    expect(folderController.getSnapshot().startAdmission).toEqual({
      allowed: false, reason: 'connectionUnavailable', canReleaseCurrent: false, localChoice: null,
    })
    folderController.chooseArtifact('fsa:tree', 'default')
    expect(folderController.downloadFile(fileB.idText)).toEqual({ kind: 'blocked', reason: 'connectionUnavailable' })
    expect(picker).not.toHaveBeenCalled()
    expect(transferStarts).toBe(0)
    expect(folderController.downloadPreviewedFile()).toEqual({ kind: 'saved-image' })
    expect(downloads).toHaveLength(1)
    await folderController.dispose()

    // 2. Single-photo share: local portable choice stays enabled after share ends, while FSA/OPFS/redownload stay blocked.
    const photoShare = {
      ...makeBrowseShare([entry]),
      automaticPhotoPreview: async () => ({
        current: { kind: 'image' as const, name: entry.name, url: 'blob:photo', mimeType: 'image/png', width: 20, height: 10 },
        imageBlob: photoBlob,
        seek: async () => { throw new Error('unused') },
        close: async () => undefined,
      }),
      inspectSelection: async () => ({
        kind: 'single-file' as const, file: entry, sourcePath: [entry.name], exactBytes: entry.expectedSize,
      }),
      subscribeConnection: (listener: (value: ReceiverConnectionSnapshot) => void) => {
        emitConnection = listener
        listener({ kind: 'connected' })
        return () => undefined
      },
      beginDownloadConnectivity: () => { transferStarts += 1; return { routes: [], close: vi.fn() } },
    } as unknown as JoinedBrowserShare

    const photoController = new ReceiverController(
      { join: async () => photoShare } as unknown as BrowserReceiverGateway,
      { windowPort: windowPort as unknown as ReceiveWindowPort },
    )
    photoController.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/photo' })
    await waitForController(photoController, s => s.preview.state === 'image' && s.output.offers?.kind === 'ready')

    emitConnection?.({ kind: 'ended', reason: 'sender-stopped' })
    const photoSnap = photoController.getSnapshot()
    expect(photoSnap.startAdmission).toEqual({
      allowed: false,
      reason: 'shareEnded',
      canReleaseCurrent: false,
      localChoice: { choiceId: 'portable:file', allowed: true, reason: null },
    })

    const saving = presentSavingActions({
      offers: photoSnap.output.offers,
      blockedBy: photoSnap.startAdmission.reason,
      localChoice: photoSnap.startAdmission.localChoice,
    })
    expect(saving.disabledReason).toBeNull()
    expect(saving.primary?.choice.choiceId).toBe('portable:file')
    expect(saving.primary?.disabledReason).toBeNull()
    const allChoices = saving.alternatives.flatMap(group => [group.primary, ...group.alternatives])
    expect(allChoices.find(c => c.choice.choiceId === 'opfs:file')?.disabledReason).not.toBeNull()
    expect(allChoices.find(c => c.choice.choiceId === 'fsa:file')?.disabledReason).not.toBeNull()

    // Retry confirmation is suppressed when the connection is already terminal.
    expect(presentSavingActions({
      offers: { kind: 'retry-required', epoch: 1n, selectionKey: 'k' },
      blockedBy: 'shareEnded',
    }).retry).toBe(false)

    // Remote options and explicit redownload stay blocked without opening pickers or transfers.
    photoController.chooseArtifact('fsa:file', 'default')
    photoController.chooseArtifact('opfs:file', 'default')
    photoController.chooseArtifact('portable:file', 'redownload')
    expect(picker).not.toHaveBeenCalled()
    expect(transferStarts).toBe(0)

    // Default portable save still delivers the in-memory photo blob locally.
    photoController.chooseArtifact('portable:file', 'default')
    expect(downloads).toHaveLength(2)
    expect(transferStarts).toBe(0)

    // Closing the preview drops the in-memory blob, so portable default save is now blocked too.
    photoController.cancelPreview()
    expect(photoController.getSnapshot().startAdmission.localChoice).toBeNull()
    photoController.chooseArtifact('portable:file', 'default')
    expect(downloads).toHaveLength(2)
    expect(transferStarts).toBe(0)

    await photoController.dispose()
  })

  it('clears stale save-unavailable banners on directory or selection changes while preserving same-selection updates', async () => {
    vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
      indexedDb: true, directoryPicker: 'unverified', opfs: false, portable: true, availableStorageBytes: null,
    }))
    const { windowPort: baseWin } = createMockDownloadWindow()
    const windowPort = {
      ...baseWin,
      indexedDB: { open: vi.fn() } as unknown as IDBFactory,
      showDirectoryPicker: vi.fn(() => { throw new DOMException('Unavailable', 'NotSupportedError') }),
    }
    const smallFile: Extract<CatalogEntry, { kind: 'file' }> = {
      ...entry, id: identity(21), idText: identityText(21), name: 'notes.txt', expectedSize: 128n,
    }
    const hugeFile: Extract<CatalogEntry, { kind: 'file' }> = {
      ...entry, id: identity(22), idText: identityText(22), name: 'archive.bin', expectedSize: 80n * MIB,
    }
    const smallDirEntry: Extract<CatalogEntry, { kind: 'directory' }> = {
      kind: 'directory', id: identity(23), idText: identityText(23), name: 'Docs',
    }
    const smallDir: BrowseDirectory = Object.freeze({
      id: smallDirEntry.id,
      idText: smallDirEntry.idText,
      path: Object.freeze(['Docs']),
      ancestry: Object.freeze([rootDirectory.idText, smallDirEntry.idText]),
    })
    const rootEntries: readonly CatalogEntry[] = [smallFile, hugeFile, smallDirEntry]
    const smallDirEntries: readonly CatalogEntry[] = [smallFile]

    let pendingInspect: Promise<void> | null = null
    const joined = {
      ...makeBrowseShare(rootEntries),
      childDirectory: () => smallDir,
      page: async (directory: BrowseDirectory) => ({
        directory,
        pageIndex: 0,
        pageCount: 1,
        omittedCount: 0n,
        entries: directory.idText === smallDir.idText ? smallDirEntries : rootEntries,
      }),
      inspectSelection: async (policy: { selected: (item: CatalogEntry, ancestry: readonly string[]) => boolean }) => {
        if (pendingInspect !== null) await pendingInspect
        const includesHuge = policy.selected(hugeFile, rootDirectory.ancestry)
        if (!includesHuge && policy.selected(smallFile, rootDirectory.ancestry)) {
          return { kind: 'single-file' as const, file: smallFile, sourcePath: [smallFile.name], exactBytes: smallFile.expectedSize }
        }
        return {
          kind: 'tree' as const,
          suggestedName: includesHuge ? 'Root' : 'Docs',
          rootPath: includesHuge ? [] : ['Docs'],
          knownFileCount: includesHuge ? 2 : 1,
          knownDirectoryCount: 0,
          knownPathBytes: includesHuge ? hugeFile.name.length + smallFile.name.length : smallFile.name.length,
          knownBytes: includesHuge ? hugeFile.expectedSize + smallFile.expectedSize : smallFile.expectedSize,
          complete: true,
        }
      },
    } as unknown as JoinedBrowserShare

    const controller = new ReceiverController(
      { join: async () => joined } as unknown as BrowserReceiverGateway,
      { windowPort: windowPort as unknown as ReceiveWindowPort },
    )
    controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/share' })
    await waitForController(controller, s => s.output.offers?.kind === 'ready' && s.rows.length === 3)

    // 1. Triggering picker-driven save-unavailable on the oversized root folder shows the banner.
    controller.chooseArtifact('fsa:tree')
    expect(controller.getSnapshot().error).toEqual({
      kind: 'save-unavailable',
      reason: 'portable-limit-exceeded',
      trigger: 'folder-picker-unavailable',
    })
    expect(controller.getSnapshot().output.offers?.kind).toBe('unavailable')

    // 2. Navigating into a smaller subfolder clears the stale red banner as offers re-plan.
    controller.openDirectory(smallDirEntry.idText)
    await waitForController(controller, s => s.breadcrumbs.length === 2 && s.output.offers?.kind === 'ready')
    expect(controller.getSnapshot().error).toBeNull()

    // 3. Navigating back while offers stay confirming, then triggering save-unavailable on a row download,
    //    must keep the banner even when same-selection offer inspection finishes afterward.
    let releaseInspect!: () => void
    pendingInspect = new Promise<void>(resolve => { releaseInspect = resolve })
    controller.openBreadcrumb(0)
    await waitForController(controller, s => s.breadcrumbs.length === 1 && s.output.offers?.kind === 'confirming')
    expect(controller.downloadFile(hugeFile.idText).kind).toBe('unavailable')
    expect(controller.getSnapshot().error).toEqual({ kind: 'save-unavailable', reason: 'portable-limit-exceeded' })
    pendingInspect = null
    releaseInspect()
    await waitForController(controller, s => s.output.offers?.kind === 'unavailable')
    expect(controller.getSnapshot().error).toEqual({ kind: 'save-unavailable', reason: 'portable-limit-exceeded' })

    // 4. Narrowing selection to a small file clears the stale save-unavailable banner.
    controller.toggleSelection(smallFile.idText)
    await waitForController(controller, s => s.output.offers?.kind === 'ready')
    expect(controller.getSnapshot().error).toBeNull()

    await controller.dispose()
  })
})

describe('reconcileReceiveBannerError', () => {
  const baseRuntime = {
    pendingSaveRetryId: null,
    activation: null,
    activeTaskId: null,
    offers: { kind: 'ready' as const, epoch: 1n, selectionKey: 'sel-a', primary: {} as never, alternatives: [] },
  }

  it('keeps save-retry only while runtime pendingSaveRetryId matches attemptId', () => {
    const alternative: ReceiverFailure = Object.freeze({
      kind: 'save-retry',
      attemptId: 'save-alt-1',
      reason: 'folder-picker-unavailable',
      targetName: 'Album',
      action: 'switch-method',
      choice: {} as never,
    })

    expect(reconcileReceiveBannerError(alternative, 'sel-a', {
      ...baseRuntime,
      pendingSaveRetryId: 'save-alt-1',
    })).toBe(alternative)
    expect(reconcileReceiveBannerError(alternative, 'sel-a', baseRuntime)).toBeNull()
    expect(reconcileReceiveBannerError(alternative, 'sel-a', {
      ...baseRuntime,
      pendingSaveRetryId: 'save-alt-2',
    })).toBeNull()
  })

  it('clears save-unavailable on selection change or new transfer start, and keeps it on same-selection updates', () => {
    const unavailable: ReceiverFailure = Object.freeze({
      kind: 'save-unavailable',
      reason: 'storage-full',
      trigger: 'folder-picker-unavailable',
    })

    // Same selection re-evaluating (e.g. stale OPFS estimate staying ready) preserves the error.
    expect(reconcileReceiveBannerError(unavailable, 'sel-a', baseRuntime)).toBe(unavailable)
    // Initial offer arrival from undefined preserves the error.
    expect(reconcileReceiveBannerError(unavailable, undefined, baseRuntime)).toBe(unavailable)

    // Changing selection or starting a download clears the stale error.
    expect(reconcileReceiveBannerError(unavailable, 'sel-a', {
      ...baseRuntime,
      offers: { kind: 'confirming', epoch: 2n, selectionKey: 'sel-b' },
    })).toBeNull()
    expect(reconcileReceiveBannerError(unavailable, 'sel-a', {
      ...baseRuntime,
      activation: { kind: 'committing', choiceId: 'opfs:zip', suggestedName: 'Docs.zip' },
    })).toBeNull()
    expect(reconcileReceiveBannerError(unavailable, 'sel-a', {
      ...baseRuntime,
      activeTaskId: 'task-1',
    })).toBeNull()
  })

  it('leaves non-save errors untouched when selection changes', () => {
    const blocked: ReceiverFailure = Object.freeze({ kind: 'blocked', reason: 'busy' })
    expect(reconcileReceiveBannerError(blocked, 'sel-a', {
      ...baseRuntime,
      offers: { kind: 'confirming', epoch: 2n, selectionKey: 'sel-b' },
    })).toBe(blocked)
    expect(reconcileReceiveBannerError('network error', 'sel-a', {
      ...baseRuntime,
      offers: { kind: 'confirming', epoch: 2n, selectionKey: 'sel-b' },
    })).toBe('network error')
  })
})
