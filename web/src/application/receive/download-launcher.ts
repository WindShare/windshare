import type { ArtifactChoice } from '../../output/model'
import type { BrowserOutputWindow, OutputSessionHandle } from '../../output/backends/contract'
import {
  startDirectoryPicker,
  type DirectoryPickerRejection,
  type DirectoryPickerResult,
} from '../../output/backends/directory-picker'
import type { OPFSEnvironment } from '../../output/backends/opfs'
import { emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { NativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError } from '../../transfer/fault'
import { artifactRootPath, discoveryPathHintsForArtifact } from '../../transfer/selection'
import type { JoinedBrowserShare } from '../browser-share/gateway'
import type { BrowserCapabilityCache } from './capability-cache'
import type {
  DownloadLaunchRequest,
  ReceiveBlockReason,
  SaveAlternativeReason,
  SingleFileDownloadOutcome,
  TerminalConnectionBlock,
} from './contracts'
import type { ExecutionState } from './execution-state'
import type { ReceiveStorage, ReceiveStoreAccess } from './receive-storage'
import { PICKER_ABORT_WINDOW_MS, PickerAbortHistory, planSaveFallback, type SaveExclusions } from './save-fallback'
import { newDownloadTask, openNewOutputSession } from './session-opener'
import type { ReceiveSessionRunner, SessionRunCallbacks } from './session-runner'
import { ReceiveBlockedError, SaveUnavailableError } from './single-file'

type LaunchOutcome = Extract<
  SingleFileDownloadOutcome,
  { readonly kind: 'started' | 'waiting-picker' | 'cancelled' | 'failed' }
>

const ALTERNATIVE_MESSAGES: Record<SaveAlternativeReason, string> = {
  'folder-picker-unavailable': 'Folder picker is unavailable for this download',
  'folder-not-selected': 'No folder was selected',
  'resumable-storage-full': 'Insufficient browser storage for resumable download',
}

export class SaveAlternativeError extends Error {
  readonly attemptId: string
  readonly reason: SaveAlternativeReason
  readonly choice: ArtifactChoice

  constructor(attemptId: string, reason: SaveAlternativeReason, choice: ArtifactChoice, cause: unknown) {
    super(ALTERNATIVE_MESSAGES[reason], { cause })
    this.name = 'SaveAlternativeError'
    this.attemptId = attemptId
    this.reason = reason
    this.choice = choice
  }
}

type LaunchOrigin =
  | Readonly<{ kind: 'draft' }>
  | Readonly<{ kind: 'shortcut'; callbacks: SessionRunCallbacks }>

interface DownloadAttempt extends DownloadLaunchRequest {
  readonly origin: LaunchOrigin
  readonly draftGeneration: number
  readonly exclusions: SaveExclusions
}

interface PendingSaveAlternative {
  readonly attemptId: string
  readonly request: DownloadAttempt
}

export interface DownloadLauncherOptions {
  readonly windowPort: BrowserOutputWindow
  readonly capabilities: BrowserCapabilityCache
  readonly storage: ReceiveStorage
  readonly execution: ExecutionState
  readonly sessions: ReceiveSessionRunner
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
 * Owns fresh download activation, synchronous directory-picker orchestration,
 * pre-activation failure reconciliation, and the single-slot pending `save-alternative`
 * retry state so UI snapshots stay pure data without nested retry closures.
 */
export class DownloadLauncher {
  readonly #options: DownloadLauncherOptions
  readonly #pickerAborts = new PickerAbortHistory()
  #pickerAttempt = 0
  #nextAlternativeId = 0
  #draftGeneration = 0
  #pendingAlternative: PendingSaveAlternative | null = null

  constructor(options: DownloadLauncherOptions) {
    this.#options = options
  }

  get activeAttemptId(): string | null {
    return this.#pendingAlternative?.attemptId ?? null
  }

  hasPendingAlternative(attemptId: string): boolean {
    return this.#pendingAlternative?.attemptId === attemptId
  }

  clearPendingAlternative(): void {
    this.#pendingAlternative = null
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
    this.clearPendingAlternative()
  }

  #isLive(request: DownloadAttempt): boolean {
    return !this.#options.isDisposed() && this.#options.currentJoinedShare() === request.joined
  }

  launch(request: DownloadLaunchRequest, origin: LaunchOrigin): LaunchOutcome {
    return this.#start({ ...request, origin, draftGeneration: this.#draftGeneration, exclusions: {} })
  }

  /** Keep the new picker inside the click's transient user activation. */
  retryAlternative(attemptId: string): boolean {
    const pending = this.#pendingAlternative
    if (pending?.attemptId !== attemptId) return false
    this.clearPendingAlternative()
    const { request } = pending
    if (!this.#isLive(request) || request.draftGeneration !== this.#draftGeneration) {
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

  #saveFailure(request: DownloadAttempt, reason: SaveAlternativeReason | 'opfs-unsupported', cause: unknown): unknown {
    const caps = this.#options.capabilities.value
    if (caps === undefined) return cause
    const plan = planSaveFallback(request, caps, reason)
    if (plan.kind === 'unavailable') return new SaveUnavailableError(plan.reason, plan)
    if (plan.kind === 'none') return cause

    // A shortcut has its own target. Expiring its retry must not silence its failure.
    if (request.draftGeneration !== this.#draftGeneration) {
      return request.origin.kind === 'shortcut' ? cause : undefined
    }
    const attemptId = `save-alt-${++this.#nextAlternativeId}`
    this.#pendingAlternative = {
      attemptId,
      request: { ...request, choice: plan.choice, exclusions: plan.exclusions },
    }
    return new SaveAlternativeError(attemptId, plan.reason, plan.choice, cause)
  }

  #publishedError(request: DownloadAttempt, error: unknown): unknown {
    // A synchronous subscriber may change the selection or launch another download during publish.
    if (!this.#isLive(request)) return
    if (error instanceof SaveAlternativeError && !this.hasPendingAlternative(error.attemptId)) return
    if (error instanceof SaveUnavailableError && request.origin.kind === 'draft' &&
        request.draftGeneration !== this.#draftGeneration) return
    return error
  }

  #dispatch(request: DownloadAttempt, error: unknown): void {
    const current = this.#publishedError(request, error)
    if (current === undefined) return
    const handler = request.origin.kind === 'shortcut' ? request.origin.callbacks.onAsyncError : undefined
    this.#options.dispatchAsyncError(current, handler)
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
    this.clearPendingAlternative()
    if (kind !== 'waiting-picker') this.#pickerAborts.reset()
    let pickedFolder: Promise<DirectoryPickerResult> | undefined
    if (kind === 'waiting-picker') {
      const picker = this.#startPicker(request.choice.choiceId)
      if (picker.kind === 'rejected') {
        const failure = this.#releaseRejectedPicker(token, picker, request)
        const error = this.#publishedError(request, failure)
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
    const error = this.#pickerFailure(request, result)
    // A definitive downgrade publishes offers synchronously, including any alternative just registered.
    if (result.reason !== 'unsupported' || !this.#options.capabilities.markDirectoryPickerUnsupported()) {
      this.#options.publish()
    }
    return error
  }

  #pickerFailure(request: DownloadAttempt, result: DirectoryPickerRejection): unknown {
    if (result.reason !== 'immediate-abort') this.#pickerAborts.reset()
    switch (result.reason) {
      case 'abort': return
      case 'other': return result.error
      case 'unsupported': return this.#saveFailure(request, 'folder-picker-unavailable', result.error)
      case 'immediate-abort': {
        if (request.draftGeneration !== this.#draftGeneration) return
        const { count, repeated } = this.#pickerAborts.record(request.key, result.rejectedAt)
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
      this.#pickerAborts.reset()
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
      this.#releaseFailedOpen(token, request, new ReceiveBlockedError(terminal))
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
      const reported = choice.backend === 'opfs' && this.#isLive(request)
        ? this.#opfsFailure(request, error)
        : error
      this.#releaseFailedOpen(token, request, reported)
      return
    }
    if (!this.#options.execution.ownsTransfer(token)) return this.#options.sessions.closeUnactivated(session)
    // A stop can precede persistence of a new reservation, before a share scan can see it.
    const blockedAfterOpen = this.#options.connectionBlock()
    if (blockedAfterOpen !== null) {
      await this.#options.sessions.closeUnactivated(session)
      this.#releaseFailedOpen(token, request, new ReceiveBlockedError(blockedAfterOpen))
      return
    }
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

  #opfsFailure(request: DownloadAttempt, error: unknown): unknown {
    if (isQuotaExceededError(error)) {
      void this.#options.capabilities.refreshStorageEstimate()
      return this.#saveFailure(request, 'resumable-storage-full', error)
    }
    if (error instanceof NativeOutputInitializationError && classifyNativeError(error) === 'not_supported') {
      this.#options.capabilities.markOpfsUnsupported()
      return this.#saveFailure(request, 'opfs-unsupported', error)
    }
    return error
  }

  #releaseFailedOpen(token: symbol, request: DownloadAttempt, error: unknown): void {
    if (!this.#options.execution.releaseTransferIfOwned(token)) return
    this.#options.publish()
    this.#dispatch(request, error)
  }
}
