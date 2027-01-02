import type { CatalogEntry } from '../../catalog/records'
import type { FrozenSelectionPolicy } from '../../catalog/selection'
import type {
  ArtifactOffers,
  ReceiveOperationDisplay,
  RestorePlatform,
  SafeNameRestoreExportResult,
  SafeNameRestorePlan,
  SafeNameRestorePrepared,
} from '../../output/model'
import { ORIGINAL_FILE_MEDIA_TYPE, triggerBrowserDownload } from '../../output/backends/browser-handoff'
import {
  planArtifactOffers,
  safeIndexedDB,
  type BrowserOutputWindow,
} from '../../output/backends/contract'
import type { OPFSEnvironment } from '../../output/backends/opfs'
import { handoffLocalPortableBlob, persistPortableHistory } from '../../output/backends/portable'
import { emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import {
  RESTORE_MANIFEST_FILENAME,
  detectRestorePlatform,
  serializeRestoreManifestJson,
  type RestorePlatformNavigator,
} from '../../output/names/restore-plan'
import type { ReceiverConnectionSnapshot } from '../../receiver/connection-state'
import type { SelectionShape } from '../../transfer/discovery'
import { classifyNativeError, isAbortError } from '../../transfer/fault'
import {
  createTaskId,
  policyFromSelectionSpec,
  selectionKey,
  selectionSpecFromPolicy,
  type SelectionSpec,
} from '../../transfer/selection'
import { initialReceiveState } from '../../transfer/state'
import type { BrowseDirectory, JoinedBrowserShare, StoppedShare } from '../browser-share/gateway'
import {
  ALLOWED_ADMISSION,
  admitReplacementDownload,
  admitRetainedAction,
  blockedAdmission,
  canForgetState,
  terminalConnectionBlock,
  type RetainedAdmissionContext,
} from './admission'
import { BrowserCapabilityCache } from './capability-cache'
import type {
  ReceiveAction,
  ReceiveAdmission,
  ReceiveBlockReason,
  ReceiveRuntimeSnapshot,
  RetainedTaskSnapshot,
  SingleFileDownloadOutcome,
  TerminalConnectionBlock,
} from './contracts'
import { DownloadLauncher } from './download-launcher'
import { ExecutionState, WorkspaceTask, type RetainedLocalCommand } from './execution-state'
import { ReceiveStorage } from './receive-storage'
import { RetainedTaskActions, type RetainedActionCallbacks } from './retained-actions'
import { RetainedTaskInventory } from './retained-inventory'
import { ReceiveSessionRunner, type SessionRunCallbacks } from './session-runner'
import {
  startSingleFileDownloadFlow,
  type SingleFileDownloadOptions,
  type SingleFileLaunchContext,
} from './single-file'
import type { BeforeUnloadEventTarget } from './unload-guard'
import type { ScreenWakeLockWindowTarget } from './wake-lock-guard'
import type { BrowserCopy, VisitCopies } from './visit-copies'

export type { RetainedActionCallbacks } from './retained-actions'
export type { SingleFileDownloadOptions } from './single-file'

export type ReceiveWindowPort =
  BrowserOutputWindow & Partial<BeforeUnloadEventTarget> & ScreenWakeLockWindowTarget

export interface ReceiveRuntimePorts {
  readonly windowPort?: ReceiveWindowPort
  readonly databaseName?: string
  readonly opfsEnv?: OPFSEnvironment
  readonly outputTrace?: OutputTraceSource
  readonly pickerClock?: () => number
}

export interface ReceiveCoordinatorOptions extends ReceiveRuntimePorts {
  readonly visitCopies?: () => VisitCopies | undefined
  readonly windowPort: ReceiveWindowPort
  readonly currentJoinedShare: () => JoinedBrowserShare | undefined
  readonly onActionError?: (error: unknown) => void
}

/**
 * Single application orchestrator for browser receive operations.
 * Owns offer planning, picker-synchronous activation, active TransferJob lifecycle,
 * and retained task inventory over the unified `ReceiveStore`.
 */
export class ReceiveCoordinator {
  readonly #options: ReceiveCoordinatorOptions
  readonly #listeners = new Set<() => void>()
  readonly #lifetimeAbort = new AbortController()
  readonly #storage: ReceiveStorage
  readonly #capabilities: BrowserCapabilityCache
  readonly #execution = new ExecutionState()
  readonly #workspace = new WorkspaceTask()
  readonly #inventory: RetainedTaskInventory
  readonly #sessions: ReceiveSessionRunner
  readonly #retainedActions: RetainedTaskActions
  readonly #launcher: DownloadLauncher
  readonly #singleFileContext: SingleFileLaunchContext
  #offerEpoch = 0n
  #offerAbort: AbortController | undefined
  #offers: ArtifactOffers | null = null
  #lastShape: SelectionShape | null = null
  #selectionSpec: SelectionSpec | null = null
  #selectionPolicy: FrozenSelectionPolicy | null = null
  #connectionBlock: TerminalConnectionBlock | null = null
  #snapshot: ReceiveRuntimeSnapshot
  #disposed = false

  constructor(options: ReceiveCoordinatorOptions) {
    this.#options = options
    this.#storage = new ReceiveStorage(safeIndexedDB(options.windowPort), options.databaseName)
    this.#capabilities = new BrowserCapabilityCache({
      windowPort: options.windowPort,
      signal: this.#lifetimeAbort.signal,
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      isDisposed: () => this.#disposed,
      onStateChange: () => this.#publishWithCurrentOffers(),
      onRecovered: () => this.retryFailedOffers(),
    })
    this.#inventory = new RetainedTaskInventory({
      storage: this.#storage,
      windowPort: options.windowPort,
      ...(options.opfsEnv === undefined ? {} : { opfsEnv: options.opfsEnv }),
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      signal: this.#lifetimeAbort.signal,
      isDisposed: () => this.#disposed,
      isLocalTask: taskId => this.#execution.ownsTask(taskId),
      onChange: () => this.#publish(),
      onAuthoritativeSync: changed => {
        const reconciled = this.#inventory.reconcileWorkspace(this.#workspace)
        if (changed || reconciled) this.#publish()
      },
    })
    this.#sessions = new ReceiveSessionRunner({
      windowPort: options.windowPort,
      execution: this.#execution,
      workspace: this.#workspace,
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      isDisposed: () => this.#disposed,
      publish: () => this.#publish(),
      onSettledRecord: record => this.#inventory.upsertRecord(record),
      onSessionFinished: () => {
        void this.#capabilities.refreshStorageEstimate()
        void this.refreshRetained()
      },
      reportError: error => this.#reportError(error),
      dispatchAsyncError: (error, custom) => this.#dispatchAsyncError(error, custom),
    })
    this.#retainedActions = new RetainedTaskActions({
      ...(options.visitCopies && { visitCopies: options.visitCopies }),
      storage: this.#storage,
      inventory: this.#inventory,
      execution: this.#execution,
      workspace: this.#workspace,
      windowPort: options.windowPort,
      ...(options.opfsEnv === undefined ? {} : { opfsEnv: options.opfsEnv }),
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      signal: this.#lifetimeAbort.signal,
      currentJoinedShare: options.currentJoinedShare,
      connectionBlock: () => this.#connectionBlock,
      isDisposed: () => this.#disposed,
      publish: () => this.#publish(),
      closeUnactivated: session => this.#sessions.closeUnactivated(session),
      runSession: input => this.#sessions.run(input),
      refreshStorageEstimate: () => { void this.#capabilities.refreshStorageEstimate() },
      dispatchAsyncError: (error, custom) => this.#dispatchAsyncError(error, custom),
    })
    this.#launcher = new DownloadLauncher({
      windowPort: options.windowPort,
      capabilities: this.#capabilities,
      storage: this.#storage,
      execution: this.#execution,
      sessions: this.#sessions,
      ...(options.visitCopies && { visitCopies: options.visitCopies }),
      signal: this.#lifetimeAbort.signal,
      ...(options.opfsEnv === undefined ? {} : { opfsEnv: options.opfsEnv }),
      ...(options.outputTrace === undefined ? {} : { outputTrace: options.outputTrace }),
      ...(options.pickerClock === undefined ? {} : { pickerClock: options.pickerClock }),
      currentJoinedShare: options.currentJoinedShare,
      connectionBlock: () => this.#connectionBlock,
      startBlockedReason: () => this.startBlockedReason(),
      isDisposed: () => this.#disposed,
      publish: () => this.#publish(),
      dispatchAsyncError: (error, custom) => this.#dispatchAsyncError(error, custom),
    })
    this.#singleFileContext = this.#createSingleFileContext()
    this.#snapshot = this.#buildSnapshot()
  }

  readonly subscribe = (listener: () => void): (() => void) => {
    this.#listeners.add(listener)
    return () => { this.#listeners.delete(listener) }
  }

  readonly getSnapshot = (): ReceiveRuntimeSnapshot => this.#snapshot

  get active(): boolean {
    return this.#execution.isTransferActive
  }

  get activeTaskId(): string | null {
    return this.#workspace.taskId
  }

  get canReleaseCurrent(): boolean {
    return !this.#execution.isTransferActive && this.#workspace.canRelease
  }

  get canRetainCurrent(): boolean {
    return !this.#execution.isTransferActive && this.#workspace.canRetain
  }

  setForegroundConnection(connection: ReceiverConnectionSnapshot | null): void {
    const block = connection === null ? null : terminalConnectionBlock(connection)
    if (this.#disposed || this.#connectionBlock === block) return
    this.#connectionBlock = block
    this.#publish()
  }

  observeStoppedShare(stop: StoppedShare): Promise<void> | undefined {
    if (!this.#disposed) return this.#retainedActions.retireShare(stop)
  }

  warmCapabilities(): void {
    if (this.#disposed) return
    if (this.#capabilities.state === 'failed') {
      this.#capabilities.retry()
    } else if (this.#capabilities.state === 'probing' && this.#capabilities.value === undefined) {
      void this.#capabilities.ensure().catch(() => undefined)
    } else if (this.#capabilities.state === 'ready') {
      void this.#capabilities.refreshStorageEstimate()
    }
  }

  /** Checks local execution-slot readiness only, for local handoffs that do not contact the sender. */
  localStartBlockedReason(): ReceiveBlockReason | null {
    return this.#execution.startBlockedReason(
      this.#options.currentJoinedShare() !== undefined,
      this.#workspace.canStartNew,
    )
  }

  /** Checks remote download admission, letting terminal share/connection states preempt local busyness. */
  startBlockedReason(): ReceiveBlockReason | null {
    return this.#connectionBlock ?? this.localStartBlockedReason()
  }

  shareNavigationBlockedReason(): ReceiveBlockReason | null {
    return this.#execution.shareNavigationBlockedReason()
  }

  async discardAfterClose(copies: readonly BrowserCopy[]): Promise<void> {
    if (!this.#disposed) throw new Error('Close the receiver before removing visit copies')
    await this.#storage.close()
    await this.#retainedActions.discardCopies(copies, this.#options.databaseName)
  }

  activeActionAdmission(action: ReceiveAction): ReceiveAdmission {
    if (this.#workspace.lifecycle === null || this.#workspace.backend === null) {
      return blockedAdmission('actionUnavailable')
    }
    if (
      this.#workspace.settling !== null ||
      (this.#execution.pendingRetained !== null && action !== 'pause' && action !== 'stop')
    ) {
      return blockedAdmission('busy')
    }
    const supported = this.#activeActions().includes(action) ||
      (!this.#sessions.waitingForLiveJob && action === 'forget' &&
        canForgetState(this.#workspace.lifecycle, this.#workspace.backend))
    if (!supported) return blockedAdmission('actionUnavailable')
    if (action === 'continue') {
      const terminal = this.#connectionBlock
      if (terminal !== null) return blockedAdmission(terminal)
      if (this.#execution.isTransferActive) return blockedAdmission('downloading')
    }
    return ALLOWED_ADMISSION
  }

  retainedActionAdmission(task: RetainedTaskSnapshot, action: ReceiveAction): ReceiveAdmission {
    if (this.#execution.activeTransferTaskId === task.taskId) return blockedAdmission('busy')
    return admitRetainedAction(task, action, this.#retainedAdmissionContext())
  }

  replacementAdmission(task: RetainedTaskSnapshot): ReceiveAdmission {
    return admitReplacementDownload(task, this.#retainedAdmissionContext())
  }

  #retainedAdmissionContext(): RetainedAdmissionContext {
    return {
      currentShareInstance: this.#options.currentJoinedShare()?.descriptor.shareInstanceId ?? null,
      hasActiveDownload: this.#execution.isTransferActive,
      hasPendingAction: this.#execution.pendingRetained !== null,
      connectionBlock: this.#connectionBlock,
    }
  }

  refreshOffers(joined: JoinedBrowserShare): void {
    if (this.#disposed) return
    this.warmCapabilities()
    this.#offerAbort?.abort()
    const abort = new AbortController()
    this.#offerAbort = abort
    const epoch = ++this.#offerEpoch
    const frozen = joined.selection.snapshot()
    const spec = selectionSpecFromPolicy(
      joined.descriptor.shareInstanceId,
      joined.descriptor.syntheticRootId,
      frozen,
    )
    const key = selectionKey(spec)
    const previousSelectionKey = this.#offers?.selectionKey ?? null
    if (previousSelectionKey !== null && previousSelectionKey !== key) {
      this.#launcher.selectionChanged()
    }
    this.#selectionSpec = spec
    this.#selectionPolicy = frozen
    this.#lastShape = null
    this.#offers = Object.freeze({ kind: 'confirming', epoch, selectionKey: key })
    this.#publish()

    void this.#computeOffers(joined, frozen, key, epoch, abort.signal)
  }

  // A new transport generation preserves both the selection and pending catalog
  // reads. Re-inspecting a settled selection would count as another user visit.
  retryFailedOffers(): void {
    if (this.#offers?.kind === 'retry-required') this.retryOffers()
  }

  retryOffers(): void {
    const joined = this.#options.currentJoinedShare()
    if (joined !== undefined) this.refreshOffers(joined)
  }

  loadRetained(): Promise<void> {
    return this.#inventory.loadAll()
  }

  ensureRetained(): Promise<void> {
    return this.#inventory.ensureAll()
  }

  refreshRetained(): Promise<void> {
    return this.#inventory.refreshAll()
  }

  saveLocalBlob(blob: Blob, suggestedName: string, mediaType = ORIGINAL_FILE_MEDIA_TYPE): boolean {
    if (this.#disposed) return false
    try {
      triggerBrowserDownload(this.#options.windowPort, blob, suggestedName, mediaType)
      return true
    } catch (error) {
      this.#traceLocalBlobFailure(error)
      return false
    }
  }

  detectRestorePlatform(): RestorePlatform {
    return detectRestorePlatform(this.#options.windowPort.navigator as RestorePlatformNavigator | undefined)
  }

  prepareSafeNameRestore(taskId: string, platform: RestorePlatform): Promise<SafeNameRestorePrepared> {
    return this.#retainedActions.prepareSafeNameRestore(taskId, platform)
  }

  exportSafeNameRestoreArtifact(taskId: string, platform: RestorePlatform): Promise<SafeNameRestoreExportResult> {
    return this.#retainedActions.exportSafeNameRestoreArtifact(taskId, platform)
  }

  downloadSafeNameRestoreManifest(plan: SafeNameRestorePlan): boolean {
    const json = serializeRestoreManifestJson(plan)
    const blob = new Blob([json], { type: 'application/json;charset=utf-8' })
    return this.saveLocalBlob(blob, RESTORE_MANIFEST_FILENAME, 'application/json;charset=utf-8')
  }

  completeLocalBlobDownload(
    choiceId: string,
    blob: Blob,
    display?: ReceiveOperationDisplay,
  ): boolean {
    const resolved = this.#resolveReadyChoice(choiceId, 'local')
    if (
      resolved === undefined ||
      resolved.choice.backend !== 'portable' ||
      resolved.choice.artifact.kind !== 'original-file'
    ) {
      return false
    }
    const now = Date.now()
    const taskId = createTaskId()
    let record: ReturnType<typeof handoffLocalPortableBlob>
    try {
      record = handoffLocalPortableBlob({
        task: Object.freeze({
          taskId,
          selection: resolved.spec,
          selectionKey: resolved.key,
          artifact: resolved.choice.artifact,
          lifecycle: initialReceiveState(taskId, now),
          ...(display === undefined ? {} : { display }),
        }),
        blob,
        windowPort: this.#options.windowPort,
        ...(this.#options.outputTrace === undefined ? {} : { trace: this.#options.outputTrace }),
        now,
      })
    } catch (error) {
      this.#traceLocalBlobFailure(error)
      this.#reportError(error)
      return false
    }
    this.#launcher.clearPendingRetry()
    this.#workspace.completeSettled(record)
    this.#inventory.upsertRecord(record)
    this.#publish()
    void this.#storage.runTaskWrite(record.taskId, async access => {
      const store = await access.openStoreOptional()
      await persistPortableHistory(store, record, this.#options.outputTrace)
    }).catch(() => undefined)
    return true
  }

  startDownload(choiceId: string, display?: ReceiveOperationDisplay): boolean {
    const resolved = this.#resolveReadyChoice(choiceId, 'remote')
    if (resolved === undefined) return false
    const selection = this.#selectionPolicy ?? policyFromSelectionSpec(resolved.spec)
    const launched = this.#launcher.launchDraft({ ...resolved, selection, display })
    if (launched.kind === 'failed') this.#reportError(launched.error)
    return launched.kind === 'started' || launched.kind === 'waiting-picker'
  }

  hasPendingSaveRetry(attemptId: string): boolean {
    return !this.#disposed && this.#launcher.hasPendingRetry(attemptId)
  }

  retrySave(attemptId: string): boolean {
    if (this.#disposed) return false
    return this.#launcher.retrySave(attemptId)
  }

  #resolveReadyChoice(choiceId: string, mode: 'local' | 'remote') {
    const blocked = mode === 'local' ? this.localStartBlockedReason() : this.startBlockedReason()
    if (this.#disposed || blocked !== null) return undefined
    const joined = this.#options.currentJoinedShare()
    const offers = this.#offers
    const spec = this.#selectionSpec
    const shape = this.#lastShape
    if (joined === undefined || offers?.kind !== 'ready' || spec === null || shape === null) return undefined
    const allChoices = [offers.primary, ...offers.alternatives]
    const choice = allChoices.find(candidate => candidate.choiceId === choiceId)
    if (choice === undefined) return undefined
    return { joined, choice, spec, shape, key: offers.selectionKey }
  }

  startSingleFileDownload(
    entry: Extract<CatalogEntry, { kind: 'file' }>,
    directory: BrowseDirectory,
    options?: SingleFileDownloadOptions,
  ): SingleFileDownloadOutcome {
    return startSingleFileDownloadFlow(this.#singleFileContext, entry, directory, options)
  }

  cancelActivation(): void {
    this.#launcher.cancelWaitingPicker()
  }

  startNewDownload(): void {
    if (this.#execution.isTransferActive) return
    this.#launcher.clearPendingRetry()
    this.#workspace.clear()
    this.#publish()
  }

  performActiveAction(action: ReceiveAction, callbacks?: RetainedActionCallbacks): void {
    if (!this.activeActionAdmission(action).allowed) return
    if ((action === 'pause' || action === 'stop') && this.#sessions.interrupt(action)) return
    const taskId = this.#workspace.taskId
    if (taskId === null) return
    const retained = this.#inventory.tasks.find(task => task.taskId === taskId)
    if (retained !== undefined) {
      this.performRetainedAction(retained, action, callbacks)
      return
    }
    this.#dispatchRetainedAction(taskId, action, callbacks)
  }

  performRetainedAction(task: RetainedTaskSnapshot, action: ReceiveAction, callbacks?: RetainedActionCallbacks): void {
    if (!this.retainedActionAdmission(task, action).allowed) return
    this.#dispatchRetainedAction(task.taskId, action, callbacks)
  }

  suspendForNewShare(): void {
    this.#connectionBlock = null
    this.#offerAbort?.abort()
    this.#offers = null
    this.#lastShape = null
    this.#selectionSpec = null
    this.#selectionPolicy = null
    this.#launcher.selectionChanged()
    this.#launcher.clearPendingRetry()
    this.#execution.clearPreRunningTransfer()
    if (!this.#execution.isRunning) this.#workspace.clear()
    this.#publish()
  }

  dispose(): Promise<void> {
    if (this.#disposed) return this.#storage.close()
    this.#disposed = true
    this.#listeners.clear()
    this.#lifetimeAbort.abort()
    this.#offerAbort?.abort()
    this.#lastShape = null
    this.#launcher.clearPendingRetry()
    this.#sessions.dispose()
    this.#execution.dispose()
    this.#workspace.clearActiveIfRunning()
    this.#snapshot = this.#buildSnapshot()
    return this.#storage.close()
  }

  #createSingleFileContext(): SingleFileLaunchContext {
    return {
      capabilities: this.#capabilities,
      isDisposed: () => this.#disposed,
      currentJoinedShare: () => this.#options.currentJoinedShare(),
      startBlockedReason: () => this.startBlockedReason(),
      launchChoice: (request, options) => this.#launcher.launchShortcut(request, launchCallbacks(options)),
      dispatchAsyncError: (error, custom) => this.#dispatchAsyncError(error, custom),
    }
  }

  #dispatchRetainedAction(
    taskId: string,
    action: ReceiveAction,
    callbacks: RetainedActionCallbacks | undefined,
  ): void {
    if (action === 'continue') {
      this.#launcher.clearPendingRetry()
      void this.#retainedActions.runContinue(taskId, callbacks)
      return
    }
    if (isLocalRetainedAction(action)) {
      this.#launcher.clearPendingRetry()
      void this.#retainedActions.runLocalAction(taskId, action, callbacks)
    }
  }

  async #computeOffers(
    joined: JoinedBrowserShare,
    frozen: FrozenSelectionPolicy,
    key: string,
    epoch: bigint,
    signal: AbortSignal,
  ): Promise<void> {
    try {
      const [, shape] = await Promise.all([
        this.#capabilities.ensure(),
        joined.inspectSelection(frozen, signal),
      ])
      if (signal.aborted || this.#disposed || epoch !== this.#offerEpoch) return
      this.#lastShape = shape
      this.#publishWithCurrentOffers()
    } catch (error) {
      if (signal.aborted || this.#disposed || epoch !== this.#offerEpoch) return
      this.#lastShape = null
      this.#offers = Object.freeze({ kind: 'retry-required', epoch, selectionKey: key })
      this.#publish()
      if (!isAbortError(error)) this.#reportError(error)
    }
  }

  #publishWithCurrentOffers(): void {
    if (this.#disposed) return
    // Inspection and quota updates can finish in either order. Publish the picker
    // and the row shortcut together, from the same current storage budget.
    const capabilities = this.#capabilities.value
    if (this.#lastShape !== null && this.#offers !== null && capabilities !== undefined) {
      const { epoch, selectionKey } = this.#offers
      this.#offers = planArtifactOffers({ epoch, selectionKey, shape: this.#lastShape, capabilities })
    }
    this.#publish()
  }

  #dispatchAsyncError(error: unknown, custom?: (error: unknown) => void): void {
    if (this.#disposed) return
    if (custom !== undefined) custom(error)
    else this.#reportError(error)
  }

  #reportError(error: unknown): void {
    if (!this.#disposed) this.#options.onActionError?.(error)
  }

  #traceLocalBlobFailure(error: unknown): void {
    emitOutputTrace(this.#options.outputTrace, 'publication', {
      backend: 'portable',
      transition: 'local_blob_failed',
      error_class: classifyNativeError(error),
    })
  }

  #activeActions(): readonly ReceiveAction[] {
    return this.#workspace.activeActions(this.#sessions.waitingForLiveJob)
  }

  #buildSnapshot(): ReceiveRuntimeSnapshot {
    return Object.freeze({
      offers: this.#offers,
      capabilitiesState: this.#capabilities.state,
      shortcutArchive: this.#capabilities.shortcutArchive,
      activation: this.#execution.activation,
      pendingSaveRetryId: this.startBlockedReason() === null ? this.#launcher.pendingRetryId : null,
      activeTaskId: this.#execution.isRunning ? this.#workspace.activeTaskId() : null,
      activeSingleFileId: this.#execution.activeSingleFileId,
      activeSelectionKey: this.#workspace.selectionKey,
      backend: this.#workspace.backend,
      lifecycle: this.#workspace.lifecycle,
      display: this.#workspace.display,
      safeRenamed: this.#workspace.safeRenamed,
      sourceOmittedEntries: this.#workspace.sourceOmittedEntries,
      sourceRevisionFailures: this.#workspace.sourceRevisionFailures,
      outageCheckpointed: this.#sessions.outageCheckpointed,
      progress: this.#workspace.progress,
      actions: this.#activeActions(),
      settling: this.#workspace.settling,
      retained: this.#inventory.snapshot(this.#execution.pendingRetained),
    })
  }

  #publish(): void {
    if (this.#disposed) return
    this.#snapshot = this.#buildSnapshot()
    for (const listener of this.#listeners) {
      try { listener() } catch { /* Subscriber failure cannot break coordinator state. */ }
    }
  }
}

function isLocalRetainedAction(action: ReceiveAction): action is RetainedLocalCommand {
  return action === 'save' || action === 'save-partial' || action === 'discard' || action === 'forget'
}

function launchCallbacks(options: SingleFileDownloadOptions | undefined): SessionRunCallbacks {
  return {
    ...(options?.onActivated === undefined ? {} : { onActivated: options.onActivated }),
    ...(options?.onAsyncError === undefined ? {} : { onAsyncError: options.onAsyncError }),
  }
}
