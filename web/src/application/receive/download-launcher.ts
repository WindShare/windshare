import type { ArtifactChoice } from '../../output/model'
import type { BrowserOutputWindow, OutputSessionHandle } from '../../output/backends/contract'
import {
  startDirectoryPicker,
  type DirectoryPickerRejection,
  type DirectoryPickerResult,
} from '../../output/backends/directory-picker'
import type { OPFSEnvironment } from '../../output/backends/opfs'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { NativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError } from '../../transfer/fault'
import { artifactRootPath, discoveryPathHintsForArtifact } from '../../transfer/selection'
import type { JoinedBrowserShare } from '../browser-share/gateway'
import type { BrowserCapabilityCache } from './capability-cache'
import type {
  DownloadLaunchRequest,
  ReceiveBlockReason,
  SaveFailureReason,
  SaveRetryAction,
  SingleFileDownloadOutcome,
  TerminalConnectionBlock,
} from './contracts'
import type { ExecutionState } from './execution-state'
import type { ReceiveStorage, ReceiveStoreAccess } from './receive-storage'
import {
  PICKER_ABORT_WINDOW_MS, PickerAbortHistory, planSaveFallback, type FallbackPlan, type SaveFailures,
} from './save-fallback'
import { newDownloadTask, openNewOutputSession } from './session-opener'
import type { ReceiveSessionRunner, SessionRunCallbacks } from './session-runner'
import type { VisitCopies } from './visit-copies'
import { ReceiveBlockedError, SaveUnavailableError } from './single-file'

type LaunchOutcome = Extract<
  SingleFileDownloadOutcome,
  { readonly kind: 'started' | 'waiting-picker' | 'cancelled' | 'failed' }
>

const SAVE_FAILURE_MESSAGES: Record<SaveFailureReason, string> = {
  'folder-picker-unavailable': 'Folder picker is unavailable for this download',
  'folder-not-selected': 'No folder was selected',
  'resumable-storage-full': 'Insufficient browser storage for resumable download',
  'resumable-storage-unavailable': 'Browser storage is unavailable for resumable download',
}

export class SaveStartError extends Error {
  readonly reason: SaveFailureReason
  readonly targetName: string

  constructor(reason: SaveFailureReason, targetName: string, cause: unknown) {
    super(SAVE_FAILURE_MESSAGES[reason], { cause })
    this.name = 'SaveStartError'
    this.reason = reason
    this.targetName = targetName
  }
}

export class SaveRetryError extends Error {
  readonly attemptId: string
  readonly reason: SaveFailureReason
  readonly targetName: string
  readonly action: SaveRetryAction
  readonly choice: ArtifactChoice

  constructor(
    attemptId: string,
    reason: SaveFailureReason,
    targetName: string,
    retry: Extract<FallbackPlan, { kind: 'retry' }>,
    cause: unknown,
  ) {
    super(SAVE_FAILURE_MESSAGES[reason], { cause })
    this.name = 'SaveRetryError'
    this.attemptId = attemptId
    this.reason = reason
    this.targetName = targetName
    this.action = retry.action
    this.choice = retry.choice
  }
}

type LaunchOrigin =
  | Readonly<{ kind: 'draft'; generation: number }>
  | Readonly<{ kind: 'shortcut'; callbacks: SessionRunCallbacks }>

interface DownloadAttempt extends DownloadLaunchRequest {
  readonly origin: LaunchOrigin
  readonly failures: SaveFailures
}

type LaunchFailure =
  | Readonly<{ kind: 'other'; error: unknown }>
  | Readonly<{
      kind: 'save'
      attemptId: string
      reason: SaveFailureReason
      cause: unknown
      fallback: FallbackPlan
    }>

interface PendingSaveRetry {
  readonly attemptId: string
  readonly request: DownloadAttempt
}

export interface DownloadLauncherOptions {
  readonly windowPort: BrowserOutputWindow
  readonly capabilities: BrowserCapabilityCache
  readonly storage: ReceiveStorage
  readonly execution: ExecutionState
  readonly sessions: ReceiveSessionRunner
  readonly visitCopies?: () => VisitCopies | undefined
  readonly signal: AbortSignal
  readonly opfsEnv?: OPFSEnvironment
  readonly outputTrace?: OutputTraceSource
  readonly pickerClock?: () => number
  readonly currentJoinedShare: () => JoinedBrowserShare | undefined
  readonly connectionBlock: () => TerminalConnectionBlock | null
  readonly startBlockedReason: () => ReceiveBlockReason | null
  readonly isDisposed: () => boolean
  readonly publish: () => void
  readonly dispatchAsyncError: (error: unknown, custom?: (error: unknown) => void) => void
}

/**
 * Keeping one pending retry here lets the UI pass only an attempt ID while
 * the launcher preserves the original selection, callbacks and user activation.
 */
export class DownloadLauncher {
  readonly #options: DownloadLauncherOptions
  readonly #pickerAborts = new PickerAbortHistory()
  #pickerAttempt = 0
  #launchSequence = 0
  #draftGeneration = 0
  #pendingRetry: PendingSaveRetry | null = null

  constructor(options: DownloadLauncherOptions) {
    this.#options = options
  }

  get pendingRetryId(): string | null {
    return this.#pendingRetry?.attemptId ?? null
  }

  get #currentAttemptId(): string {
    return `save-${this.#launchSequence}`
  }

  hasPendingRetry(attemptId: string): boolean {
    return this.#pendingRetry?.attemptId === attemptId
  }

  clearPendingRetry(): void {
    this.#pendingRetry = null
  }

  cancelWaitingPicker(): void {
    if (!this.#options.execution.cancelWaitingPicker()) return
    this.#pickerAborts.reset()
    this.#options.publish()
  }

  selectionChanged(): void {
    // A pending picker or storage open can fail after the user changes A → B → A.
    this.#draftGeneration++
    this.#pickerAborts.reset()
    if (this.#pendingRetry?.request.origin.kind === 'draft') this.clearPendingRetry()
  }

  #isStaleDraft(request: DownloadAttempt): boolean {
    return request.origin.kind === 'draft' && request.origin.generation !== this.#draftGeneration
  }

  #isLive(request: DownloadAttempt): boolean {
    return !this.#options.isDisposed() && this.#options.currentJoinedShare() === request.joined
  }

  launchDraft(request: DownloadLaunchRequest): LaunchOutcome {
    return this.#start({ ...request, origin: { kind: 'draft', generation: this.#draftGeneration }, failures: {} })
  }

  launchShortcut(request: DownloadLaunchRequest, callbacks: SessionRunCallbacks): LaunchOutcome {
    return this.#start({ ...request, origin: { kind: 'shortcut', callbacks }, failures: {} })
  }

  /** Keep the new picker inside the click's transient user activation. */
  retrySave(attemptId: string): boolean {
    const pending = this.#pendingRetry
    if (pending?.attemptId !== attemptId) return false
    this.clearPendingRetry()
    const { request } = pending
    if (!this.#isLive(request) || this.#isStaleDraft(request)) {
      this.#options.publish()
      return false
    }
    const blocked = this.#options.startBlockedReason()
    if (blocked !== null) {
      this.#options.publish()
      this.#dispatch(request, new ReceiveBlockedError(blocked))
      return false
    }
    const launched = this.#start(request)
    if (launched.kind === 'failed') this.#dispatch(request, launched.error)
    return launched.kind === 'started' || launched.kind === 'waiting-picker'
  }

  #saveFailure(request: DownloadAttempt, reason: SaveFailureReason, cause: unknown): LaunchFailure {
    const caps = this.#options.capabilities.value
    const attemptId = this.#currentAttemptId
    const fallback: FallbackPlan = caps === undefined || this.#isStaleDraft(request)
      ? { kind: 'none' }
      : planSaveFallback(request, caps, reason)
    if (fallback.kind === 'retry') {
      this.#pendingRetry = {
        attemptId,
        request: { ...request, choice: fallback.choice, failures: fallback.failures },
      }
    }
    return { kind: 'save', attemptId, reason, cause, fallback }
  }

  #publishedError(request: DownloadAttempt, failure: LaunchFailure | undefined): unknown {
    if (!this.#isLive(request) || failure === undefined) return
    if (failure.kind === 'other') return failure.error
    const { attemptId, reason, cause, fallback } = failure
    // A synchronous subscriber can start another download or edit just the draft during publication.
    if (attemptId !== this.#currentAttemptId) return
    const staleDraft = this.#isStaleDraft(request)
    emitOutputTrace(this.#options.outputTrace, 'output_reservation', {
      transition: 'save_start_failed', attempt_id: attemptId, origin: request.origin.kind,
      choice_id: request.choice.choiceId, backend: diagnosticBackendName(request.choice.backend),
      reason, stale_draft: staleDraft, fallback: staleDraft ? 'none' : fallback.kind,
      ...(!staleDraft && fallback.kind === 'retry'
        ? { retry_action: fallback.action, retry_choice_id: fallback.choice.choiceId }
        : {}),
    })
    if (staleDraft) {
      if (reason === 'folder-not-selected') return
      return new SaveStartError(reason, request.choice.suggestedName, cause)
    }
    switch (fallback.kind) {
      case 'retry': return this.hasPendingRetry(attemptId)
        ? new SaveRetryError(attemptId, reason, request.choice.suggestedName, fallback, cause)
        : undefined
      case 'unavailable': return new SaveUnavailableError(fallback.reason, fallback)
      case 'none': return cause
    }
  }

  #dispatch(request: DownloadAttempt, error: unknown): void {
    if (error === undefined || !this.#isLive(request)) return
    const handler = request.origin.kind === 'shortcut' ? request.origin.callbacks.onAsyncError : undefined
    this.#options.dispatchAsyncError(error, handler)
  }

  #startPicker(choiceId: string) {
    return startDirectoryPicker({
      windowPort: this.#options.windowPort,
      choiceId,
      attempt: ++this.#pickerAttempt,
      ...(this.#options.outputTrace === undefined ? {} : { trace: this.#options.outputTrace }),
      ...(this.#options.pickerClock === undefined ? {} : { now: this.#options.pickerClock }),
    })
  }

  #start(request: DownloadAttempt): LaunchOutcome {
    const kind = request.choice.backend === 'fsa' ? 'waiting-picker' : 'opening'
    const token = this.#options.execution.claimLaunch(
      kind,
      request.choice.choiceId,
      request.choice.suggestedName,
      request.choice.artifact.singleFileId,
    )
    if (token === null) {
      this.#options.publish()
      return Object.freeze({ kind: 'failed', error: new Error('Another receive operation is already active') })
    }
    this.#launchSequence++
    this.clearPendingRetry()
    this.#pickerAborts.begin(request.key)
    let pickedFolder: Promise<DirectoryPickerResult> | undefined
    if (kind === 'waiting-picker') {
      const picker = this.#startPicker(request.choice.choiceId)
      if (picker.kind === 'rejected') {
        const error = this.#releaseRejectedPicker(token, picker, request)
        if (error === undefined) return Object.freeze({ kind: 'cancelled' })
        return Object.freeze({ kind: 'failed', error })
      }
      pickedFolder = picker.result
    }
    this.#options.publish()
    void this.#executeNewDownload(request, token, pickedFolder)
    return Object.freeze({ kind: kind === 'waiting-picker' ? 'waiting-picker' : 'started' })
  }

  #releaseRejectedPicker(token: symbol, result: DirectoryPickerRejection, request: DownloadAttempt): unknown {
    if (!this.#options.execution.releaseTransferIfOwned(token)) return
    if (!this.#isLive(request)) {
      this.#options.publish()
      return
    }
    const failure = this.#pickerFailure(request, result)
    // A definitive downgrade publishes offers synchronously, including any retry just registered.
    if (result.reason !== 'unsupported' || !this.#options.capabilities.markDirectoryPickerUnsupported()) {
      this.#options.publish()
    }
    return this.#publishedError(request, failure)
  }

  #pickerFailure(request: DownloadAttempt, result: DirectoryPickerRejection): LaunchFailure | undefined {
    if (result.reason !== 'immediate-abort') this.#pickerAborts.reset()
    switch (result.reason) {
      case 'abort': return
      case 'other': return { kind: 'other', error: result.error }
      case 'unsupported': return this.#saveFailure(request, 'folder-picker-unavailable', result.error)
      case 'immediate-abort': {
        if (this.#isStaleDraft(request)) return
        const { count, repeated } = this.#pickerAborts.record(result.rejectedAt)
        const picker = this.#options.capabilities.value?.directoryPicker
        if (picker !== 'unverified' && !repeated) return
        emitOutputTrace(this.#options.outputTrace, 'output_reservation', {
          backend: 'file_system_access', transition: 'picker_fallback_suggested',
          picker_attempt: this.#pickerAttempt, choice_id: request.choice.choiceId, picker,
          immediate_aborts: count, window_ms: PICKER_ABORT_WINDOW_MS,
        })
        return this.#saveFailure(request, 'folder-not-selected', result.error)
      }
    }
  }

  async #executeNewDownload(
    request: DownloadAttempt,
    token: symbol,
    pickedFolder: Promise<DirectoryPickerResult> | undefined,
  ): Promise<void> {
    let parentHandle: FileSystemDirectoryHandle | undefined
    if (pickedFolder !== undefined) {
      const result = await pickedFolder
      if (result.kind === 'rejected') {
        const error = this.#releaseRejectedPicker(token, result, request)
        this.#dispatch(request, error)
        return
      }
      if (!this.#options.execution.transitionToOpening(token)) return
      parentHandle = result.handle
      if (!this.#options.capabilities.markDirectoryPickerSelected()) this.#options.publish()
    }
    await this.#options.storage.run(access =>
      this.#openDownload(access, request, token, parentHandle))
  }

  async #openDownload(
    access: ReceiveStoreAccess,
    request: DownloadAttempt,
    token: symbol,
    parentHandle: FileSystemDirectoryHandle | undefined,
  ): Promise<void> {
    if (!this.#options.execution.ownsTransfer(token)) return
    // Re-check terminal connection state after async picker resolution so we never
    // reserve empty disk placeholders or failed IDB records for a dead session.
    const terminal = this.#options.connectionBlock()
    if (terminal !== null) {
      this.#releaseFailedOpen(token, request, { kind: 'other', error: new ReceiveBlockedError(terminal) })
      return
    }
    const { joined, choice, selection, key } = request
    const taskInput = newDownloadTask(request)

    let session: OutputSessionHandle | undefined
    try {
      session = await openNewOutputSession({
        backend: choice.backend,
        task: taskInput,
        parentHandle,
        windowPort: this.#options.windowPort,
        ...(this.#options.opfsEnv === undefined ? {} : { opfsEnv: this.#options.opfsEnv }),
        ...(this.#options.outputTrace === undefined ? {} : { outputTrace: this.#options.outputTrace }),
        ...access,
        signal: this.#options.signal,
      })
    } catch (error) {
      if (!this.#options.execution.ownsTransfer(token)) return
      const reported: LaunchFailure = choice.backend === 'opfs' && this.#isLive(request)
        ? this.#opfsFailure(request, error)
        : { kind: 'other', error }
      this.#releaseFailedOpen(token, request, reported)
      return
    }
    if (!this.#options.execution.ownsTransfer(token)) return this.#options.sessions.closeUnactivated(session)
    this.#pickerAborts.reset()
    // A stop can precede persistence of a new reservation, before a share scan can see it.
    const blockedAfterOpen = this.#options.connectionBlock()
    if (blockedAfterOpen !== null) {
      await this.#options.sessions.closeUnactivated(session)
      this.#releaseFailedOpen(token, request, { kind: 'other', error: new ReceiveBlockedError(blockedAfterOpen) })
      return
    }
    if (session.record?.backend === 'opfs') this.#options.visitCopies?.()?.remember(session.record)
    await this.#options.sessions.run({
      transferToken: token,
      joined,
      session,
      selection,
      activeSelectionKey: key,
      rootPath: artifactRootPath(choice.artifact),
      discoveryPathHints: discoveryPathHintsForArtifact(selection, choice.artifact),
      singleFileId: choice.artifact.singleFileId ?? null,
      isZipArchive: choice.artifact.kind === 'zip-archive',
      display: session.record?.display ?? taskInput.display ?? null,
      initialLifecycle: taskInput.lifecycle,
      ...(request.origin.kind === 'shortcut' ? { callbacks: request.origin.callbacks } : {}),
    })
  }

  #opfsFailure(request: DownloadAttempt, error: unknown): LaunchFailure {
    if (isQuotaExceededError(error)) {
      void this.#options.capabilities.refreshStorageEstimate()
      return this.#saveFailure(request, 'resumable-storage-full', error)
    }
    if (error instanceof NativeOutputInitializationError && classifyNativeError(error) === 'not_supported') {
      this.#options.capabilities.markOpfsUnsupported()
      return this.#saveFailure(request, 'resumable-storage-unavailable', error)
    }
    return { kind: 'other', error }
  }

  #releaseFailedOpen(token: symbol, request: DownloadAttempt, failure: LaunchFailure): void {
    if (!this.#options.execution.releaseTransferIfOwned(token)) return
    // A stale quota estimate may route every fresh row click through OPFS before the same picker.
    if (failure.kind !== 'save' || failure.reason !== 'resumable-storage-full') this.#pickerAborts.reset()
    this.#options.publish()
    this.#dispatch(request, this.#publishedError(request, failure))
  }
}
