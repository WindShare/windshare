import { blockedAdmission } from '../application/receive/admission'
import { SelectionPolicy } from '../catalog/selection'
import type { BrowserReceiverGateway, BrowsePage, JoinedBrowserShare } from '../application/browser-share/gateway'
import { JoinedShareObservation } from '../application/browser-share/joined-observation'
import { CapabilityLifecycle } from '../application/browser-share/capability-lifecycle'
import type { Suite02CapabilityLink } from '../crypto/suite02-link'
import type {
  ReceiveAction,
  RetainedTaskSnapshot,
  SingleFileDownloadOutcome,
} from '../application/receive/contracts'
import { ReceiveCoordinator, type ReceiveCoordinatorOptions } from '../application/receive/coordinator'
import type {
  RestorePlatform,
  SafeNameRestoreExportResult,
  SafeNameRestorePlan,
  SafeNameRestorePrepared,
} from '../output/model'
import type { SourceRevisionFailure } from '../transfer/state'
import type { CapturedLocation } from './capability/location'
import type { ReceiverControllerOptions } from './controller/contracts'
import {
  mapReceiverFailure,
  outcomeFailure,
  previewDownloadResultFromOutcome,
  type AsyncActionCallbacks,
  type ChooseArtifactIntent,
  type PreviewDownloadResult,
  type ReplacementActionCallbacks,
} from './controller/failures'
import { ShareJoinCoordinator } from './controller/join-coordinator'
import { BrowserNavigationCoordinator } from './controller/navigation'
import { ReceiverProjections } from './controller/projections'
import {
  initialReceiverSnapshot,
  receiverProgressSnapshot,
  reconcileReceiveBannerError,
  resolveStartAdmission,
} from './controller-state'
import { projectDraft, scopeSelection } from './draft/model'
import { SelectionDraftScope } from './draft/scope'
import { ReceiverExperienceObservability } from './experience/observability'
import { suppressesPreviewOriginalDownload, type ReceiverFailure, type ReceiverSnapshot, type ShareIdentity } from './model'
import { ReceiveOperationTransitions } from './operation-ownership/transitions'
import { presentReceiveOutput } from './output'
import { PreviewController } from './preview-controller'

export { formatPublicError } from '../application/browser-share/capability-lifecycle'
export type { DiagnosticFormatter } from '../application/browser-share/capability-lifecycle'
export { captureLocation } from './capability/location'
export type { CapturedLocation, LocationCaptureOptions } from './capability/location'
export type { ReceiverControllerOptions } from './controller/contracts'
export type { AsyncActionCallbacks, ChooseArtifactIntent, PreviewDownloadResult, ReplacementActionCallbacks } from './controller/failures'
export type { ReceiverTraceEvent } from '../application/receive/contracts'

export class ReceiverController {
  readonly presentation: ReceiverProjections
  readonly #receive: ReceiveCoordinator
  readonly #capabilityLifecycle: CapabilityLifecycle
  readonly #capabilityIntake: ReceiverControllerOptions['capabilityIntake']
  readonly #preferences: ReceiverControllerOptions['preferences']
  readonly #listeners = new Set<() => void>()
  readonly #experienceTrace: ReceiverExperienceObservability
  readonly #previews: PreviewController
  readonly #browse: BrowserNavigationCoordinator
  readonly #joinedObservation: JoinedShareObservation
  readonly #joins: ShareJoinCoordinator
  readonly #unsubscribeReceive: () => void
  readonly #unsubscribePreferences: (() => void) | undefined
  readonly #operationTransitions: ReceiveOperationTransitions
  readonly #draftScope = new SelectionDraftScope()
  #saveRetryScope: Readonly<{ attemptId: string; scope: 'share' | 'preview' }> | null = null
  #snapshot: ReceiverSnapshot
  #transitionBase: ReceiverSnapshot | undefined
  #joined: JoinedBrowserShare | undefined
  #disposed = false

  constructor(
    gateway: Pick<BrowserReceiverGateway, 'join'>,
    options: ReceiverControllerOptions = {},
  ) {
    this.#preferences = options.preferences
    this.#experienceTrace = new ReceiverExperienceObservability(options.trace)
    this.#capabilityLifecycle = new CapabilityLifecycle(options)
    this.#capabilityIntake = options.capabilityIntake
    this.#receive = new ReceiveCoordinator({
      windowPort: (options.windowPort ?? globalThis) as ReceiveCoordinatorOptions['windowPort'],
      ...(options.databaseName === undefined ? {} : { databaseName: options.databaseName }),
      ...(options.opfsEnv === undefined ? {} : { opfsEnv: options.opfsEnv }),
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      ...(options.pickerClock === undefined ? {} : { pickerClock: options.pickerClock }),
      currentJoinedShare: () => this.#joined,
      visitCopies: () => this.#capabilityLifecycle.pickup,
      onActionError: error => this.#publishActionError(error),
    })
    this.#browse = new BrowserNavigationCoordinator({
      commitPage: page => this.#commitShareTransition(() => {
        this.#pageCommitted(page)
        this.#browse.publishPage(page)
      }),
      currentJoinedShare: () => this.#joined,
      isDisposed: () => this.#disposed,
      snapshot: () => this.#snapshot,
      publish: snapshot => this.#publish(snapshot),
      publicError: error => this.#publicError(error),
      ...(options.recordFailure === undefined ? {} : { recordFailure: options.recordFailure }),
    })
    this.#joinedObservation = new JoinedShareObservation({
      onConnection: session => {
        // Admission changes can notify synchronously, including on rollback to an ended share.
        const next = Object.freeze({ ...this.#snapshot, ...session })
        this.#snapshot = next
        this.#receive.setForegroundConnection(session.connection)
        if (this.#snapshot === next) this.#publish(next)
      },
      onCatalogScanProgress: (joined, progress) => this.#browse.catalogScanProgress(joined, progress),
      onProtocolGeneration: joined => {
        if (!this.#joins.isJoining && joined === this.#joined && this.#draftScope.directory !== undefined) {
          this.#receive.retryFailedOffers()
        }
      },
    })
    this.#snapshot = this.#applyReceiveSnapshot(initialReceiverSnapshot())
    this.presentation = new ReceiverProjections(
      this.#snapshot,
      (task, action) => this.retainedActionAdmission(task, action),
      action => this.activeLifecycleActionAdmission(action),
    )
    this.#unsubscribeReceive = this.#receive.subscribe(() => {
      if (!this.#disposed) this.#publish(this.#applyReceiveSnapshot(this.#snapshot))
    })
    this.#unsubscribePreferences = this.#preferences?.subscribe(() => {
      if (!this.#disposed) this.#publish(this.#applyReceiveSnapshot(this.#snapshot))
    })
    this.#previews = new PreviewController({
      snapshot: () => this.#snapshot,
      publish: snapshot => this.#publish(snapshot),
      publicError: error => this.#publicError(error),
      ...(options.recordFailure === undefined ? {} : { recordFailure: options.recordFailure }),
      ...(options.trace === undefined ? {} : { trace: options.trace }),
    })
    this.#operationTransitions = new ReceiveOperationTransitions({
      coordinator: this.#receive,
      currentJoinedShare: () => this.#joined,
      isDisposed: () => this.#disposed,
      snapshot: () => this.#snapshot,
      publish: snapshot => this.#publish(snapshot),
      mapFailure: error => this.#mapFailure(error, 'share'),
      onActionError: error => this.#publishActionError(error),
      recordIntent: action => this.recordExperienceIntent(action),
      beginProjection: joined => this.#beginSelectionProjection(joined),
      browse: this.#browse,
      previews: this.#previews,
      experienceTrace: this.#experienceTrace,
    })
    this.#joins = new ShareJoinCoordinator({
      gateway,
      capabilityLifecycle: this.#capabilityLifecycle,
      receive: this.#receive,
      browse: this.#browse,
      draftScope: this.#draftScope,
      joinedObservation: this.#joinedObservation,
      previews: this.#previews,
      cancelPendingReplacement: () => this.#operationTransitions.cancelPendingReplacement(),
      currentJoinedShare: () => this.#joined,
      setJoinedShare: joined => { this.#joined = joined },
      isDisposed: () => this.#disposed,
      snapshot: () => this.#snapshot,
      transition: change => this.#commitShareTransition(change),
      publish: snapshot => this.#publish(snapshot),
      recordIntent: action => this.recordExperienceIntent(action),
      requestReconnect: () => this.requestReconnect(),
      beginSelectionProjection: joined => this.#beginSelectionProjection(joined),
      openAutomaticPhotoPreview: (joined, share, page) => this.#openAutomaticPhotoPreview(joined, share, page),
      ...(options.recordFailure === undefined ? {} : { recordFailure: options.recordFailure }),
      ...(options.trace === undefined ? {} : { trace: options.trace }),
    })
  }

  readonly subscribe = (listener: () => void): (() => void) => {
    this.#listeners.add(listener)
    return () => this.#listeners.delete(listener)
  }

  readonly getSnapshot = (): ReceiverSnapshot => this.#transitionBase ?? this.#snapshot

  readonly getOwnershipSnapshot = () => Object.freeze({
    currentPageEntries: this.#browse.entryCount,
    receiveOperationActive: this.#receive.active,
  })

  initialize(captured: CapturedLocation): void {
    if (this.#disposed) return
    this.openLocation(captured)
  }

  ensureDownloads(): Promise<void> { return this.#receive.ensureRetained() }

  refreshDownloads(): Promise<void> { return this.#receive.refreshRetained() }

  openLocation(captured: CapturedLocation): void {
    if (this.#disposed) return
    try { this.#capabilityIntake?.accept(captured) } catch {
      // Optional presentation intent must not prevent a capability from joining.
    }
    if (captured.capabilityInput !== null) this.#joins.open(captured.capabilityInput, captured.pageUrl).catch(() => undefined)
  }

  canAcceptCapability(): boolean { return this.#joins.canAcceptCapability() }

  acceptCapability(capability: Suite02CapabilityLink): boolean {
    return this.#joins.acceptCapability(capability)
  }

  get canRetryJoin(): boolean { return this.#capabilityLifecycle.retryable !== undefined }

  get isPickupVisit(): boolean { return this.#capabilityLifecycle.pickup !== undefined }

  prepareEndAccess() {
    const visit = this.#capabilityLifecycle.pickup
    if (!visit || this.#disposed) return null
    return {
      busy: this.#receive.shareNavigationBlockedReason() !== null,
      copies: visit.list().map(({ taskId, fileName }) => ({ taskId, fileName })),
      cleanup: (ids: ReadonlySet<string>) => {
        const selected = visit.selected(ids)
        return () => this.#receive.discardAfterClose(selected)
      },
    }
  }

  retryJoin(): void { this.#joins.retry() }

  requestReconnect(): void {
    if (this.#disposed) return
    this.recordExperienceIntent('reconnect-now')
    if (!this.#joins.requestReconnect()) this.#joined?.requestReconnect()
  }

  continueJoinWaiting(): void {
    if (this.#disposed) return
    this.recordExperienceIntent('continue-connection-wait')
    this.#joins.continueWaiting()
  }

  cancelJoin(): void {
    this.#commitShareTransition(() => this.#joins.cancel())
  }

  dismissJoinFailure(): void {
    this.#commitShareTransition(() => this.#joins.dismissFailure())
  }

  recordExperienceIntent(action: string): void {
    this.#experienceTrace.intent(action, this.#snapshot)
  }

  toggleSelection(id: string): void {
    this.recordExperienceIntent('toggle-selection')
    const joined = this.#joined
    const page = this.#browse.page
    const entry = this.#browse.entry(id)
    if (this.#disposed || joined === undefined || page === undefined || entry === undefined) return
    if (this.#snapshot.draft.mode !== 'selection') joined.replaceSelection(new SelectionPolicy(false))
    this.#snapshot = Object.freeze({ ...this.#snapshot, draft: { ...this.#snapshot.draft, mode: 'selection' as const } })
    joined.selection.toggle(entry, page.directory.ancestry)
    this.#refreshDraft(joined, page)
  }

  enterSelectionMode(): void {
    this.recordExperienceIntent('enter-selection')
    const joined = this.#joined
    const page = this.#browse.page
    if (this.#disposed || joined === undefined || page === undefined || this.#snapshot.draft.mode === 'selection') return
    joined.replaceSelection(new SelectionPolicy(false))
    this.#snapshot = Object.freeze({ ...this.#snapshot, draft: { ...this.#snapshot.draft, mode: 'selection' as const } })
    this.#refreshDraft(joined, page)
  }

  exitSelectionMode(): void {
    this.recordExperienceIntent('exit-selection')
    const joined = this.#joined
    const page = this.#browse.page
    const directory = this.#draftScope.directory
    if (this.#disposed || joined === undefined || page === undefined || directory === undefined) return
    joined.replaceSelection(scopeSelection(directory))
    this.#snapshot = Object.freeze({ ...this.#snapshot, draft: { ...this.#snapshot.draft, mode: 'scope' as const } })
    this.#refreshDraft(joined, page)
  }

  selectPage(): void {
    this.recordExperienceIntent('select-page')
    const joined = this.#joined
    const page = this.#browse.page
    if (this.#disposed || joined === undefined || page === undefined) return
    if (this.#snapshot.draft.mode !== 'selection') joined.replaceSelection(new SelectionPolicy(false))
    this.#snapshot = Object.freeze({ ...this.#snapshot, draft: { ...this.#snapshot.draft, mode: 'selection' as const } })
    for (const entry of page.entries) joined.selection.set(entry, page.directory.ancestry, true)
    this.#refreshDraft(joined, page)
  }

  clearSelection(): void {
    this.recordExperienceIntent('clear-selection')
    const joined = this.#joined
    const page = this.#browse.page
    if (this.#disposed || joined === undefined || page === undefined) return
    joined.replaceSelection(new SelectionPolicy(false))
    this.#snapshot = Object.freeze({ ...this.#snapshot, draft: { ...this.#snapshot.draft, mode: 'selection' as const } })
    this.#refreshDraft(joined, page)
  }

  openDirectory(id: string): void {
    this.recordExperienceIntent('open-directory')
    this.#browse.openDirectory(id)
  }

  openBreadcrumb(index: number): void {
    this.recordExperienceIntent('open-breadcrumb')
    this.#browse.openBreadcrumb(index)
  }

  showPage(index: number): void {
    this.recordExperienceIntent('show-page')
    this.#browse.showPage(index)
  }

  retryDirectory(): void {
    this.recordExperienceIntent('retry-directory')
    this.#browse.retryDirectory()
  }

  previewFile(id: string): void {
    this.recordExperienceIntent('preview-file')
    const joined = this.#joined
    const page = this.#browse.page
    const entry = this.#browse.entry(id)
    if (joined === undefined || page === undefined || entry?.kind !== 'file') return
    this.#previews.open(joined, entry, page.directory)
  }

  cancelPreview(): void { this.#previews.cancel() }
  seekPreview(seconds: number): void { this.#previews.seek(seconds) }
  previewMediaPresented(presentationId: number): void { this.#previews.mediaPresented(presentationId) }
  previewMediaFailed(presentationId: number): void { this.#previews.mediaFailed(presentationId) }

  chooseArtifact(choiceId: string, intent: ChooseArtifactIntent = 'default'): void {
    this.recordExperienceIntent('choose-saving-outcome')
    if (intent === 'default' && this.#tryCompleteSinglePhotoBlob(choiceId)) return
    if (this.#receive.startBlockedReason() !== null) return
    this.#operationTransitions.cancelPendingReplacement()
    this.#clearReplacementSelectedStatus()
    if (this.#snapshot.error !== null) this.#publish({ ...this.#snapshot, error: null })
    const display = Object.freeze({
      objectLabel: this.#snapshot.draft.label,
      createdAtMilliseconds: Date.now(),
    })
    this.#previews.yieldToReceiving()
    this.#receive.startDownload(choiceId, display)
  }

  downloadFile(id: string): SingleFileDownloadOutcome {
    this.recordExperienceIntent('download-single-file')
    if (this.#snapshot.error !== null) this.#publish({ ...this.#snapshot, error: null })
    const page = this.#browse.page
    const entry = this.#browse.entry(id)
    if (this.#disposed || page === undefined || entry?.kind !== 'file') {
      return Object.freeze({ kind: 'blocked', reason: 'actionUnavailable' })
    }
    if (this.#receive.startBlockedReason() === null) {
      this.#operationTransitions.cancelPendingReplacement()
      this.#clearReplacementSelectedStatus()
      this.#previews.yieldToReceiving()
    }
    const outcome = this.#receive.startSingleFileDownload(entry, page.directory, {
      display: Object.freeze({ objectLabel: entry.name, createdAtMilliseconds: Date.now() }),
    })
    const failure = outcomeFailure(outcome, error => this.#publicError(error))
    if (failure !== null) this.#publish({ ...this.#snapshot, error: this.#recordRetryScope(failure, 'share') })
    return outcome
  }

  downloadPreviewedFile(callbacks?: AsyncActionCallbacks): PreviewDownloadResult {
    const target = this.#previews.activeTarget()
    const preview = this.#snapshot.preview
    if (this.#disposed || target === undefined || preview.state === 'idle') {
      return Object.freeze({ kind: 'failed', failure: Object.freeze({ kind: 'blocked', reason: 'actionUnavailable' }) })
    }
    if (preview.state === 'error' && suppressesPreviewOriginalDownload(preview.failure)) {
      return Object.freeze({ kind: 'failed', failure: preview.failure })
    }
    const previewState = preview.state
    if (target.imageBlob !== undefined) {
      this.recordExperienceIntent('save-preview-image')
      if (this.#receive.saveLocalBlob(target.imageBlob, target.entry.name)) {
        return Object.freeze({ kind: 'saved-image' })
      }
      return Object.freeze({
        kind: 'failed',
        failure: Object.freeze({ kind: 'save-unavailable', reason: 'no-safe-destination' }),
      })
    }
    this.recordExperienceIntent('download-preview-file')
    if (this.#receive.startBlockedReason() === null) {
      this.#operationTransitions.cancelPendingReplacement()
      this.#clearReplacementSelectedStatus()
    }
    const fileId = target.entry.idText
    const closeOnActivate = previewState === 'loading' || previewState === 'error'
    const outcome = this.#receive.startSingleFileDownload(target.entry, target.directory, {
      display: Object.freeze({ objectLabel: target.entry.name, createdAtMilliseconds: Date.now() }),
      onActivated: () => {
        if (!closeOnActivate || this.#disposed) return
        const current = this.#snapshot.preview
        if ((current.state === 'loading' || current.state === 'error') && current.fileId === fileId) {
          this.#previews.cancel()
        }
      },
      onAsyncError: error => {
        if (this.#disposed) return
        const current = this.#snapshot.preview
        const canHandle =
          current.state !== 'idle' &&
          current.fileId === fileId &&
          callbacks?.onAsyncFailure !== undefined
        const handled = canHandle && callbacks.onAsyncFailure(this.#mapFailure(error, 'preview'))
        if (!handled) {
          this.#publishActionError(error)
        }
      },
    })
    const result = previewDownloadResultFromOutcome(outcome, error => this.#publicError(error))
    return result.kind === 'failed'
      ? Object.freeze({ kind: 'failed', failure: this.#recordRetryScope(result.failure, 'preview') })
      : result
  }

  retrySave(attemptId: string): boolean {
    if (this.#disposed) return false
    const currentError = this.#snapshot.error
    const matchesShareError =
      typeof currentError === 'object' &&
      currentError?.kind === 'save-retry' &&
      currentError.attemptId === attemptId
    if (!this.#receive.hasPendingSaveRetry(attemptId)) {
      if (matchesShareError) this.#publish({ ...this.#snapshot, error: null })
      return false
    }
    let scope: 'share' | 'preview' = matchesShareError ? 'share' : 'preview'
    if (this.#saveRetryScope?.attemptId === attemptId) {
      scope = this.#saveRetryScope.scope
    }
    this.#saveRetryScope = null
    this.recordExperienceIntent('retry-save')
    // Clear the current banner synchronously before launching so a synchronous picker
    // cancellation matches async cancellation instead of leaving the stale prompt visible.
    if (matchesShareError) this.#publish({ ...this.#snapshot, error: null })
    if (this.#receive.startBlockedReason() === null) {
      this.#operationTransitions.cancelPendingReplacement()
      this.#clearReplacementSelectedStatus()
      if (scope === 'share') this.#previews.yieldToReceiving()
    }
    return this.#receive.retrySave(attemptId)
  }

  cancelPreparing(): void {
    this.recordExperienceIntent('cancel-preparing')
    this.#receive.cancelActivation()
    if (this.#joined !== undefined) this.#beginSelectionProjection(this.#joined)
  }

  retryOutputConfirmation(): void { this.#receive.retryOffers() }

  activeLifecycleActionAdmission(action: ReceiveAction) {
    return this.#receive.activeActionAdmission(action)
  }

  performLifecycleAction(action: ReceiveAction, callbacks?: AsyncActionCallbacks): void {
    this.#operationTransitions.performLifecycleAction(action, callbacks)
  }

  get canRetainCurrentOperation(): boolean { return this.#receive.canRetainCurrent }

  retainCurrentOperation(): Promise<boolean> { return this.#operationTransitions.retainCurrentOperation() }

  retainedActionAdmission(task: RetainedTaskSnapshot, action: ReceiveAction) {
    return this.#receive.retainedActionAdmission(task, action)
  }

  performRetainedAction(task: RetainedTaskSnapshot, action: ReceiveAction, callbacks?: AsyncActionCallbacks): void {
    this.#operationTransitions.performRetainedAction(task, action, callbacks)
  }

  replacementAdmission(task: RetainedTaskSnapshot) {
    const admission = this.#receive.replacementAdmission(task)
    if (admission.allowed && this.#snapshot.share === null) {
      return blockedAdmission('matchingShare')
    }
    return admission
  }

  prepareReplacementDownload(
    task: RetainedTaskSnapshot,
    failure: SourceRevisionFailure,
    callbacks?: ReplacementActionCallbacks,
  ): void {
    this.#operationTransitions.prepareReplacementDownload(task, failure, callbacks)
  }

  startNewReceiveOperation(): void { this.#operationTransitions.startNewReceiveOperation() }

  detectRestorePlatform(): RestorePlatform { return this.#receive.detectRestorePlatform() }

  prepareSafeNameRestore(taskId: string, platform: RestorePlatform): Promise<SafeNameRestorePrepared> {
    return this.#receive.prepareSafeNameRestore(taskId, platform)
  }

  exportSafeNameRestoreArtifact(taskId: string, platform: RestorePlatform): Promise<SafeNameRestoreExportResult> {
    return this.#receive.exportSafeNameRestoreArtifact(taskId, platform)
  }

  downloadSafeNameRestoreManifest(plan: SafeNameRestorePlan): boolean {
    return this.#receive.downloadSafeNameRestoreManifest(plan)
  }

  mapTaskFailure(error: unknown) {
    return mapReceiverFailure(error, err => this.#publicError(err))
  }

  async dispose(): Promise<void> {
    if (this.#disposed) return
    this.#disposed = true
    this.#saveRetryScope = null
    const closingJoins = this.#joins.dispose()
    this.#operationTransitions.cancelPendingReplacement()
    this.#browse.cancel(new DOMException('Receiver disposed', 'AbortError'))
    this.#joinedObservation.close()
    this.#unsubscribeReceive()
    this.#unsubscribePreferences?.()
    await Promise.allSettled([
      closingJoins,
      this.#receive.dispose(),
      this.#previews.close(),
      ...(this.#joined === undefined ? [] : [this.#joined.close()]),
    ])
    this.#listeners.clear()
    this.presentation.close()
  }

  #openAutomaticPhotoPreview(joined: JoinedBrowserShare, share: ShareIdentity | null, page: BrowsePage): void {
    if (share?.kind === 'photo' && page.directory.idText === joined.descriptor.syntheticRootId && !this.#receive.active) {
      const entry = page.entries[0]
      if (entry?.kind === 'file') this.#previews.openAutomaticPhoto(joined, entry, page.directory)
    }
  }

  #beginSelectionProjection(joined: JoinedBrowserShare): void {
    if (this.#draftScope.directory === undefined) return
    this.#receive.refreshOffers(joined)
  }

  #pageCommitted(page: BrowsePage): void {
    const joined = this.#joined
    if (joined === undefined) return
    const { share, draft, transition } = this.#draftScope.commitPage(
      joined,
      page,
      this.#snapshot.draft.mode,
      this.#snapshot.share,
    )
    this.#snapshot = Object.freeze({ ...this.#snapshot, share, draft, replacementStatus: null })
    if (transition !== 'page-updated') this.#beginSelectionProjection(joined)
    this.#openAutomaticPhotoPreview(joined, share, page)
    if (!(share?.kind === 'browser' && share.singleFolder && page.directory.idText === joined.descriptor.syntheticRootId)) {
      // The synthetic wrapper is not the directory the recipient came to browse.
      queueMicrotask(() => { if (this.#joined === joined && !this.#disposed) void this.ensureDownloads() })
    }
  }

  #refreshDraft(joined: JoinedBrowserShare, page: BrowsePage): void {
    const directory = this.#draftScope.directory
    if (directory === undefined) return
    this.#snapshot = Object.freeze({
      ...this.#snapshot,
      ...(this.#snapshot.replacementStatus === 'selected' ? { replacementStatus: null } : {}),
      draft: projectDraft(this.#snapshot.draft.mode, directory, joined.selection, this.#snapshot.share),
    })
    this.#browse.publishPage(page)
    this.#beginSelectionProjection(joined)
  }

  #clearReplacementSelectedStatus(): void {
    if (this.#snapshot.replacementStatus === 'selected') {
      this.#publish({ ...this.#snapshot, replacementStatus: null })
    }
  }

  #singlePhotoLocalChoiceId(snapshot: ReceiverSnapshot): string | null {
    const share = snapshot.share
    if (share?.kind !== 'photo') return null
    const target = this.#previews.activeTarget()
    if (target?.imageBlob === undefined || target.entry.idText !== share.file.id) return null
    const offers = snapshot.output.offers
    if (offers?.kind !== 'ready') return null
    const choices = [offers.primary, ...offers.alternatives]
    return choices.find(choice => choice.backend === 'portable' && choice.artifactKind === 'original-file')?.choiceId ?? null
  }

  #tryCompleteSinglePhotoBlob(choiceId: string): boolean {
    if (this.#singlePhotoLocalChoiceId(this.#snapshot) !== choiceId) return false
    if (this.#receive.localStartBlockedReason() !== null) return true
    const target = this.#previews.activeTarget()
    if (target?.imageBlob === undefined) return false
    if (this.#snapshot.error !== null) this.#publish({ ...this.#snapshot, error: null })
    const display = Object.freeze({
      objectLabel: this.#snapshot.draft.label,
      createdAtMilliseconds: Date.now(),
    })
    this.#receive.completeLocalBlobDownload(choiceId, target.imageBlob, display)
    return true
  }

  #publishActionError(error: unknown): void {
    this.#publish({
      ...this.#snapshot,
      error: this.#mapFailure(error, 'share'),
    })
  }

  #mapFailure(error: unknown, scope: 'share' | 'preview'): ReceiverFailure {
    return this.#recordRetryScope(mapReceiverFailure(error, err => this.#publicError(err)), scope)
  }

  #recordRetryScope(failure: ReceiverFailure, scope: 'share' | 'preview'): ReceiverFailure {
    if (typeof failure !== 'string' && failure.kind === 'save-retry') {
      this.#saveRetryScope = Object.freeze({ attemptId: failure.attemptId, scope })
    }
    return failure
  }

  #publicError(error: unknown): string { return this.#capabilityLifecycle.publicError(error) }

  #language() { return this.#preferences?.getSnapshot().language ?? 'en' }

  #applyReceiveSnapshot(snapshot: ReceiverSnapshot): ReceiverSnapshot {
    const runtime = this.#receive.getSnapshot()
    return Object.freeze({
      ...snapshot,
      error: reconcileReceiveBannerError(
        snapshot.error,
        snapshot.output.offers?.selectionKey,
        runtime,
      ),
      output: presentReceiveOutput(runtime, this.#language()),
      progress: receiverProgressSnapshot(runtime.progress),
      retained: runtime.retained,
      taskDisplay: runtime.display,
      activeReceiveOperationId: runtime.activeTaskId,
    })
  }

  // Connection replay, offer planning and preview teardown can all notify synchronously.
  // Readers keep the previous revision until the entire share transition is staged.
  #commitShareTransition<T>(change: () => T): T {
    if (this.#transitionBase) return change()
    const base = this.#snapshot
    this.#transitionBase = base
    let result: T
    try {
      result = change()
    } catch (error) {
      this.#snapshot = base
      throw error
    } finally {
      this.#transitionBase = undefined
    }
    if (this.#snapshot !== base) this.#publish(this.#snapshot)
    return result
  }

  #publish(snapshot: ReceiverSnapshot): void {
    if (this.#transitionBase) {
      this.#snapshot = Object.freeze(snapshot)
      return
    }
    const localChoiceId = this.#singlePhotoLocalChoiceId(snapshot)
    const startAdmission = resolveStartAdmission(
      this.#snapshot.startAdmission,
      this.#receive.startBlockedReason() ?? (snapshot.share === null ? 'connectFirst' : null),
      this.#receive.canReleaseCurrent,
      localChoiceId,
      localChoiceId === null ? null : this.#receive.localStartBlockedReason(),
    )
    this.#snapshot = Object.freeze({
      ...snapshot,
      activeReceiveOperationId: this.#receive.getSnapshot().activeTaskId,
      startAdmission,
    })
    if (this.#disposed) return
    const composition = this.presentation.stage(this.#snapshot)
    this.#experienceTrace.publish(this.#snapshot, composition)
    this.presentation.publish()
    for (const listener of this.#listeners) listener()
  }
}
