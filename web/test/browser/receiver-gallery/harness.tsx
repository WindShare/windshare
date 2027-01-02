import { useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { flushSync } from 'react-dom'
import type { ReceiveAction, RetainedTaskSnapshot } from '../../../src/application/receive/contracts'
import type {
  RestorePlatform,
  SafeNameRestoreExportResult,
  SafeNameRestorePlan,
  SafeNameRestorePrepared,
  SaveBackendKind,
} from '../../../src/output/model'
import {
  buildSafeNameRestorePlan,
  detectRestorePlatform,
  formatInlineRestoreCommand,
  renderRestoreArtifact,
} from '../../../src/output/names/restore-plan'
import type { ReceiveFileRecord } from '../../../src/output/store/types'
import { initialReceiveState, transitionReceiveState, type ReceiveLifecycleState } from '../../../src/transfer/state'
import { ReceiverApp } from '../../../src/ui/ReceiverApp'
import type { ReceiverController } from '../../../src/ui/controller'
import { ReceiverProjections } from '../../../src/ui/controller/projections'
import { EMPTY_PREVIEW, type ReceiverSnapshot } from '../../../src/ui/model'
import { presentReceiveOutput } from '../../../src/ui/output'
import { PortalApp } from '../../../src/ui/portal/PortalApp'
import { usePortalCopy } from '../../../src/ui/portal/locales/use-portal-copy'
import { browserPreferences, initializeBrowserPreferences } from '../../../src/ui/preferences/browser'
import { ReceiverDownloads } from '../../../src/ui/receiver-presentation/ReceiverTasks'
import { TASK_FIXTURES } from '../../../src/ui/tasks/fixtures'
import '../../../src/index.css'
import '../../../src/App.css'
import {
  gallerySnapshot,
  photoPreview,
  ROOT_ROWS,
  SCENARIOS,
  type CompletedDownloadScenario,
  type GallerySnapshot,
  type Scenario,
} from './fixtures'
import { syntheticVideo } from './video'

let root: Root | undefined
let active: GalleryController | undefined

class GalleryController {
  #snapshot: ReceiverSnapshot
  #output: GallerySnapshot['output']
  readonly #unsubscribe: () => void
  #presentOutput = () => presentReceiveOutput(this.#output, browserPreferences.getSnapshot().language)
  readonly #listeners = new Set<() => void>()
  readonly intents: string[] = []
  #videoUrl: string | undefined
  holdVideoSeeks = false
  #presentedSeconds = 0
  readonly presentation: ReceiverProjections
  ensureDownloads = async () => undefined
  refreshDownloads = async () => undefined

  constructor(snapshot: GallerySnapshot) {
    this.#output = snapshot.output
    this.#snapshot = { ...snapshot, output: this.#presentOutput() }
    this.presentation = new ReceiverProjections(
      this.#snapshot,
      this.retainedActionAdmission,
      this.activeLifecycleActionAdmission,
    )
    this.#unsubscribe = browserPreferences.subscribe(() => {
      if (browserPreferences.getSnapshot().language !== this.#snapshot.output.language) {
        this.#publish({ output: this.#presentOutput() })
      }
    })
  }

  close = () => {
    this.#unsubscribe()
    if (this.#videoUrl !== undefined) URL.revokeObjectURL(this.#videoUrl)
  }

  getSnapshot = () => this.#snapshot

  subscribe = (listener: () => void) => {
    this.#listeners.add(listener)
    return () => this.#listeners.delete(listener)
  }

  #publish(patch: Partial<ReceiverSnapshot>) {
    this.#snapshot = { ...this.#snapshot, ...patch }
    this.presentation.commit(this.#snapshot)
    for (const listener of this.#listeners) listener()
  }

  recordExperienceIntent = (action: string) => { this.intents.push(action) }
  submitReceive = () => { this.intents.push('submit-key'); return 'accepted' as const }
  cancelSubmission = () => {}
  dismissJoinFailure = () => { this.intents.push('dismiss-join-failure') }

  toggleSelection = (id: string) => {
    this.intents.push('toggle:' + id)
    const rows = this.#snapshot.rows.map(row => row.id === id
      ? { ...row, selection: row.selection === 'selected' ? 'unselected' as const : 'selected' as const }
      : row)
    this.#publish({
      rows,
      draft: {
        ...this.#snapshot.draft,
        mode: 'selection',
        scope: 'selected',
        empty: !rows.some(row => row.selection !== 'unselected'),
      },
    })
  }

  enterSelectionMode = () => this.#publish({ draft: { ...this.#snapshot.draft, mode: 'selection', scope: 'selected' } })
  exitSelectionMode = () => this.#publish({ draft: { ...this.#snapshot.draft, mode: 'scope', scope: 'current-folder', empty: false } })
  clearSelection = () => this.#publish({
    rows: this.#snapshot.rows.map(row => ({ ...row, selection: 'unselected' })),
    draft: { ...this.#snapshot.draft, mode: 'selection', scope: 'selected', empty: true },
  })
  selectPage = () => this.#publish({
    rows: this.#snapshot.rows.map(row => ({ ...row, selection: 'selected' })),
    draft: { ...this.#snapshot.draft, mode: 'selection', scope: 'selected', empty: false },
  })
  openDirectory = (id: string) => {
    this.intents.push('open-directory:' + id)
    this.#publish({
      breadcrumbs: [{ id: 'root', name: 'Summer photos' }, { id, name: 'Selected folder' }],
      rows: [{ id: 'child', kind: 'file', name: 'Portrait.png', expectedSize: 524_288n, selection: 'selected' }],
      pageIndex: 0,
      pageCount: 1,
    })
  }
  openBreadcrumb = () => this.#publish({ breadcrumbs: [{ id: 'root', name: 'Summer photos' }], rows: ROOT_ROWS, pageCount: 2 })
  showPage = (pageIndex: number) => {
    this.intents.push('page:' + pageIndex)
    this.#publish({ pageIndex, rows: ROOT_ROWS.map(row => ({ ...row, id: row.id + '-page-' + pageIndex })) })
  }
  retryDirectory = () => this.#publish({ browse: { kind: 'ready', error: null } })

  previewFile = (id: string) => {
    this.intents.push('preview:' + id)
    if (this.#snapshot.share?.kind === 'video') {
      const name = this.#snapshot.share.name
      this.#publish({ preview: { state: 'loading', fileId: id, name } })
      syntheticVideo().then(video => {
        this.#videoUrl = video.url
        this.#publish({
          preview: {
            state: 'video', fileId: id, name, ...video, presentationId: 2,
            requestedSeconds: 0, decodeSeconds: 0, seeking: false, failure: null,
          },
        })
      }).catch(() => this.previewMediaFailed())
      return
    }
    this.#publish({
      preview: this.#snapshot.share?.kind === 'file'
        ? { state: 'error', fileId: id, name: this.#snapshot.share.name, failure: 'This format cannot be previewed in this browser.' }
        : photoPreview(true, id),
    })
  }

  cancelPreview = () => this.#publish({ preview: EMPTY_PREVIEW })

  seekPreview = (seconds: number) => {
    this.intents.push('seek:' + seconds)
    const preview = this.#snapshot.preview
    if (preview.state !== 'video') return
    this.#publish({ preview: { ...preview, requestedSeconds: seconds, seeking: true, failure: null } })
    if (!this.holdVideoSeeks) this.completeVideoSeek(seconds).catch(() => this.previewMediaFailed())
  }

  completeVideoSeek = async (seconds: number, decoderUrl?: string, decodeSeconds = seconds) => {
    const preview = this.#snapshot.preview
    if (preview.state !== 'video') throw new Error('No video preview is open')
    const bytes = await fetch(this.#videoUrl!).then(response => response.blob())
    if (this.#snapshot.preview !== preview) return
    URL.revokeObjectURL(this.#videoUrl!)
    this.#videoUrl = URL.createObjectURL(bytes)
    this.#publish({
      preview: {
        ...preview, seeking: false, failure: null, requestedSeconds: seconds, decodeSeconds,
        presentationId: preview.presentationId + 1, url: decoderUrl ?? this.#videoUrl,
      },
    })
  }

  failVideoSeek = (message: string) => {
    const preview = this.#snapshot.preview
    if (preview.state !== 'video') throw new Error('No video preview is open')
    this.#publish({ preview: { ...preview, seeking: false, failure: message, requestedSeconds: this.#presentedSeconds } })
  }

  previewMediaPresented = (id: number) => {
    this.intents.push('presented:' + id)
    const preview = this.#snapshot.preview
    if (preview.state === 'video' && preview.presentationId === id) this.#presentedSeconds = preview.requestedSeconds
  }

  previewMediaFailed = () => {
    this.#publish({ preview: { state: 'error', fileId: 'photo', name: 'Photo', failure: 'The browser could not decode this preview.' } })
  }

  chooseArtifact = (id: string) => { this.intents.push('choose:' + id) }
  downloadFile = (id: string) => {
    this.intents.push('download-file:' + id)
    return { kind: 'started' as const }
  }
  downloadPreviewedFile = () => {
    this.intents.push('download-previewed')
    return { kind: 'saved-image' as const }
  }
  retryOutputConfirmation = () => { this.intents.push('retry-output') }
  cancelPreparing = () => { this.intents.push('cancel-preparing') }
  performLifecycleAction = () => { this.intents.push('task-action') }
  retainedActionAdmission = () => ({ allowed: true, reason: null })
  replacementAdmission = () => ({ allowed: true, reason: null })
  activeLifecycleActionAdmission = () => ({ allowed: true, reason: null })
  canRetainCurrentOperation = false
  retainCurrentOperation = async () => false

  performRetainedAction = (task: RetainedTaskSnapshot, action: ReceiveAction) => {
    this.intents.push(`retained:${task.taskId}:${action}`)
  }

  completeDownload = (kind: CompletedDownloadScenario) => {
    const facts = TASK_FIXTURES[kind === 'published' ? 'saved-cleanup' : 'browser-handoff']!
    const source = facts.lifecycle
    let lifecycle: ReceiveLifecycleState = source
    let backend: SaveBackendKind = 'portable'
    let actions: readonly ReceiveAction[] = ['forget']
    if (kind === 'published') {
      backend = 'fsa'
    } else if (kind === 'workspace' && source.kind === 'download-started') {
      lifecycle = { ...source, retained: true }
      backend = 'opfs'
      actions = ['save', 'discard']
    }
    const display = {
      objectLabel: this.#snapshot.share?.name ?? 'Shared files',
      createdAtMilliseconds: facts.display!.createdAtMilliseconds,
      ...(kind === 'published' ? { destinationLabel: 'Downloads' } : {}),
    }
    this.#output = {
      ...this.#output,
      backend,
      lifecycle,
      actions,
      activeTaskId: null,
      activeSelectionKey: 'gallery-selection',
    }
    const retainedTask: RetainedTaskSnapshot = {
      taskId: lifecycle.taskId,
      shareInstance: this.#snapshot.share?.shareInstance ?? 'gallery-share',
      selectionKey: 'gallery-selection',
      backend,
      lifecycle,
      display,
      actions,
      activeElsewhere: false,
      canSavePartial: false,
    }
    this.#publish({
      activeReceiveOperationId: null,
      startAdmission: { allowed: true, reason: null, canReleaseCurrent: false, localChoice: null },
      taskDisplay: display,
      output: this.#presentOutput(),
      retained: {
        ...this.#snapshot.retained,
        tasks: [
          ...this.#snapshot.retained.tasks.filter(task => task.taskId !== lifecycle.taskId),
          retainedTask,
        ],
      },
    })
  }

  advanceProgress = (progress: Partial<ReceiverSnapshot['progress']>) => {
    this.#publish({ progress: { ...this.#snapshot.progress, ...progress } })
  }

  updatePathActivity = (pathActivity: ReceiverSnapshot['pathActivity']) => this.#publish({ pathActivity })
  updateConnection = (connection: ReceiverSnapshot['connection']) => this.#publish({ connection })

  requestReconnect = () => {
    this.intents.push('reconnect-now')
    this.updateConnection({ kind: 'reconnecting', activity: { kind: 'connecting' } })
  }

  startNewReceiveOperation = () => undefined
  prepareReplacementDownload = () => undefined

  detectRestorePlatform = (): RestorePlatform => detectRestorePlatform()

  prepareSafeNameRestore = async (_taskId: string, platform: RestorePlatform): Promise<SafeNameRestorePrepared> => {
    const sample = this.#output.safeRenamed?.sample ?? []
    const files: Pick<ReceiveFileRecord, 'path' | 'fsaPath' | 'status'>[] = sample.map(entry => ({
      path: entry.logicalPath,
      fsaPath: [...entry.logicalPath.slice(0, -1), entry.physicalName],
      status: 'completed' as const,
    }))
    const plan = buildSafeNameRestorePlan({
      task: {
        artifact: { kind: 'directory-tree', name: 'Summer photos' },
        target: {
          kind: 'fsa',
          parentHandle: { name: 'Downloads' } as FileSystemDirectoryHandle,
          reservedName: 'Summer photos',
          collisionIndex: 0,
          singleFile: false,
          reservedAtMs: 0,
        },
        lifecycle: this.#output.lifecycle ?? transitionReceiveState(initialReceiveState('gallery'), {
          kind: 'saved', savedFiles: 1n, savedBytes: 1n,
        }),
      },
      files,
      platform,
    })
    return Object.freeze({ plan, inlineCommand: formatInlineRestoreCommand(plan, platform) })
  }

  exportSafeNameRestoreArtifact = async (taskId: string, platform: RestorePlatform): Promise<SafeNameRestoreExportResult> => {
    this.intents.push(`export-restore:${taskId}:${platform}`)
    const { plan } = await this.prepareSafeNameRestore(taskId, platform)
    const artifact = renderRestoreArtifact(plan, platform)
    return Object.freeze({
      fileName: artifact.suggestedName,
      runCommand: artifact.runCommand(artifact.suggestedName),
      directoryLabel: plan.targetFolderLabel,
    })
  }

  downloadSafeNameRestoreManifest = (plan: SafeNameRestorePlan): boolean => {
    this.intents.push(`download-restore-manifest:${plan.targetFolderLabel}`)
    return true
  }

  mapTaskFailure = (error: unknown) => error instanceof Error ? error.message : String(error)
}

export async function mountGallery(scenario: Scenario = 'folder'): Promise<void> {
  root?.unmount()
  active?.close()
  initializeBrowserPreferences()
  active = new GalleryController(await gallerySnapshot(scenario))
  Object.assign(window, {
    windshareGalleryEvidence: galleryEvidence,
    windshareCompleteDownload: active.completeDownload,
    windshareAdvanceProgress: active.advanceProgress,
    windshareUpdatePathActivity: active.updatePathActivity,
    windshareUpdateConnection: active.updateConnection,
    windshareHoldVideoSeeks: holdVideoSeeks,
    windshareCompleteVideoSeek: completeVideoSeek,
    windshareFailVideoSeek: active.failVideoSeek,
  })
  const container = document.createElement('div')
  container.dataset.galleryScenario = scenario
  const toolbar = document.createElement('nav')
  toolbar.setAttribute('aria-label', 'Synthetic fixture gallery')
  toolbar.style.cssText = 'padding:8px 16px;background:#edf2ef;font:13px system-ui'
  const label = document.createElement('label')
  label.textContent = 'Synthetic scenario: '
  const select = document.createElement('select')
  select.setAttribute('aria-label', 'Synthetic scenario')
  for (const value of SCENARIOS) select.add(new Option(value, value, false, scenario === value))
  select.onchange = () => { void mountGallery(select.value as Scenario) }
  label.append(select)
  toolbar.append(label)
  document.body.replaceChildren(toolbar, container)
  root = createRoot(container)
  const gallery = active
  const controller = gallery as unknown as ReceiverController
  function PortalSurface() {
    const [open, setOpen] = useState(false)
    const copy = usePortalCopy()
    return <PortalApp
      controller={gallery}
      downloads={<ReceiverDownloads
        controller={controller}
        open={open}
        onOpenChange={setOpen}
        entryLabel={copy.downloads}
        entryDescription={copy.downloadsDescription}
      />}
    />
  }
  function ReceiverSurface() {
    const [open, setOpen] = useState(false)
    const handleOpenChange = (next: boolean) => {
      if (next && !open) void controller.refreshDownloads()
      setOpen(next)
    }
    return <ReceiverApp controller={controller} downloadsOpen={open} onDownloadsOpenChange={handleOpenChange} />
  }
  flushSync(() => root!.render(scenario.startsWith('portal') ? <PortalSurface /> : <ReceiverSurface />))
}

export function holdVideoSeeks() { active!.holdVideoSeeks = true }

export function completeVideoSeek(seconds: number, decoderUrl?: string, decodeSeconds?: number) {
  return active!.completeVideoSeek(seconds, decoderUrl, decodeSeconds)
}

export function galleryEvidence() {
  const snapshot = active!.getSnapshot()
  return {
    intents: [...active!.intents],
    taskId: snapshot.output.lifecycle?.taskId ?? null,
    taskLabel: snapshot.taskDisplay?.objectLabel ?? null,
    taskBytes: snapshot.progress.writtenBytes.toString(),
    draftEmpty: snapshot.draft.empty,
  }
}
