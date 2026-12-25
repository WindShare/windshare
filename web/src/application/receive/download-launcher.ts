import type { ArtifactChoice, ArtifactOffers } from '../../output/model'
import {
  planArtifactOffers,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
  type OutputSessionHandle,
} from '../../output/backends/contract'
import {
  startDirectoryPicker,
  type DirectoryPickerRejection,
  type DirectoryPickerResult,
} from '../../output/backends/directory-picker'
import type { OPFSEnvironment } from '../../output/backends/opfs'
import type { OutputTraceSource } from '../../output/diagnostics'
import { NativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError, type NativeErrorClass } from '../../transfer/fault'
import { artifactRootPath, discoveryPathHintsForArtifact } from '../../transfer/selection'
import type { JoinedBrowserShare } from '../browser-share/gateway'
import type { BrowserCapabilityCache } from './capability-cache'
import type {
  DownloadLaunchRequest,
  ReceiveBlockReason,
  SaveAlternativeReason,
  SaveUnavailableReason,
  SingleFileDownloadOutcome,
  TerminalConnectionBlock,
} from './contracts'
import type { ExecutionState } from './execution-state'
import type { ReceiveStorage, ReceiveStoreAccess } from './receive-storage'
import { newDownloadTask, openNewOutputSession } from './session-opener'
import type { ReceiveSessionRunner, SessionRunCallbacks } from './session-runner'
import { ReceiveBlockedError, SaveUnavailableError } from './single-file'

export type OpfsExclusion = 'quota' | 'unsupported'

export interface SaveAlternativeExclusions {
  readonly opfs?: OpfsExclusion
  readonly fsa?: boolean
}

const EMPTY_EXCLUSIONS: SaveAlternativeExclusions = Object.freeze({})

export type LaunchOutcome = Extract<
  SingleFileDownloadOutcome,
  { readonly kind: 'started' | 'waiting-picker' | 'cancelled' | 'failed' }
>

export interface OpfsOpenFailureCapabilities {
  readonly value: BrowserOutputCapabilities | undefined
  refreshStorageEstimate(): Promise<void>
  markOpfsUnsupported(): void
}

export interface DirectoryPickerFailureCapabilities {
  readonly value: BrowserOutputCapabilities | undefined
  markDirectoryPickerUnavailable(errorClass?: NativeErrorClass): boolean
}

export class SaveAlternativeError extends Error {
  readonly attemptId: string
  readonly reason: SaveAlternativeReason
  readonly choice: ArtifactChoice

  constructor(
    attemptId: string,
    reason: SaveAlternativeReason,
    choice: ArtifactChoice,
    cause?: unknown,
  ) {
    super(
      reason === 'folder-picker-unavailable'
        ? 'Folder picker is unavailable for this download'
        : 'Insufficient browser storage for resumable download',
      cause === undefined ? undefined : { cause },
    )
    this.name = 'SaveAlternativeError'
    this.attemptId = attemptId
    this.reason = reason
    this.choice = choice
  }
}

export interface DirectoryPickerReconciliation {
  readonly error: unknown
  readonly capabilitiesChanged: boolean
}

type ExcludedOffersPlan =
  | Readonly<{ kind: 'ready'; offers: Extract<ArtifactOffers, { readonly kind: 'ready' }> }>
  | Readonly<{ kind: 'unavailable'; reason: SaveUnavailableReason }>
  | Readonly<{ kind: 'other' }>

function planOffersWithExclusions(
  request: Pick<DownloadLaunchRequest, 'shape' | 'key'>,
  caps: BrowserOutputCapabilities,
  exclusions: SaveAlternativeExclusions,
): ExcludedOffersPlan {
  const effectiveCaps: BrowserOutputCapabilities = {
    ...caps,
    directoryPicker: exclusions.fsa ? 'unavailable' : caps.directoryPicker,
    opfs: exclusions.opfs !== undefined ? false : caps.opfs,
  }
  const offers = planArtifactOffers({
    epoch: 0n,
    selectionKey: request.key,
    shape: request.shape,
    capabilities: effectiveCaps,
  })
  if (offers.kind === 'ready') return Object.freeze({ kind: 'ready', offers })
  if (offers.kind === 'unavailable') {
    // Setting `opfs: false` hides `storage-full` inside `unavailableOfferReason` while
    // `storage.estimate()` is still stale. Restore `storage-full` when OPFS remains supported
    // and was excluded specifically because an open attempt hit quota.
    const reason: SaveUnavailableReason =
      exclusions.opfs === 'quota' && caps.opfs ? 'storage-full' : offers.reason
    return Object.freeze({ kind: 'unavailable', reason })
  }
  return Object.freeze({ kind: 'other' })
}

/**
 * Reconciles a rejected directory picker attempt without silently starting another format:
 * - Cancellation (`abort`, or `immediate-abort` on standard/verified hosts) clears activation
 *   with no error or capability change so desktop sessions never receive false picker alerts.
 * - Permission denials (`NotAllowedError`), `SecurityError`, and unexpected faults (`other`)
 *   preserve their native error semantics without demoting direct folder saving.
 * - Deterministic host incapability (`unsupported`, or `immediate-abort` on a host with an
 *   unverified directory picker) disables cached FSA support and surfaces either a one-click
 *   non-FSA alternative or the resulting `SaveUnavailableError` annotated with picker context.
 */
export function reconcileDirectoryPickerRejection(
  rejection: DirectoryPickerRejection,
  capabilities: DirectoryPickerFailureCapabilities,
  request: Pick<DownloadLaunchRequest, 'shape' | 'key'>,
  exclusions: SaveAlternativeExclusions,
  registerAlternative: (choice: ArtifactChoice, nextExclusions: SaveAlternativeExclusions) => string,
): DirectoryPickerReconciliation {
  if (rejection.reason === 'abort') return Object.freeze({ error: undefined, capabilitiesChanged: false })
  if (rejection.reason === 'other') return Object.freeze({ error: rejection.error, capabilitiesChanged: false })
  if (rejection.reason === 'immediate-abort' && capabilities.value?.directoryPicker !== 'unverified') {
    return Object.freeze({ error: undefined, capabilitiesChanged: false })
  }

  const caps = capabilities.value
  if (caps === undefined) {
    const capabilitiesChanged = capabilities.markDirectoryPickerUnavailable(classifyNativeError(rejection.error))
    return Object.freeze({ error: rejection.error, capabilitiesChanged })
  }

  // Register any fallback alternative before downgrading capabilities because
  // `markDirectoryPickerUnavailable` notifies subscribers synchronously.
  const nextExclusions: SaveAlternativeExclusions = Object.freeze({ ...exclusions, fsa: true })
  const planned = planOffersWithExclusions(request, caps, nextExclusions)
  let error: unknown
  if (planned.kind === 'ready') {
    const attemptId = registerAlternative(planned.offers.primary, nextExclusions)
    error = new SaveAlternativeError(
      attemptId,
      'folder-picker-unavailable',
      planned.offers.primary,
      rejection.error,
    )
  } else if (planned.kind === 'unavailable') {
    error = new SaveUnavailableError(planned.reason, { trigger: 'folder-picker-unavailable' })
  }

  const capabilitiesChanged = capabilities.markDirectoryPickerUnavailable(classifyNativeError(rejection.error))
  return Object.freeze({ error, capabilitiesChanged })
}

/**
 * Reconciles cached OPFS capabilities after a zero-write `openNewOutputSession` failure:
 * - Quota failures refresh estimates without disabling OPFS for other downloads.
 * - Deterministic `NotSupportedError` clears cached OPFS support without silently switching
 *   backends, surfacing `SaveUnavailableError` only when no browser destination remains.
 * - Transient or ambiguous failures (`dom_unknown`, locks, aborts) leave capabilities intact.
 */
export function reconcileOpfsOpenFailure(
  error: unknown,
  capabilities: OpfsOpenFailureCapabilities,
  request: Pick<DownloadLaunchRequest, 'shape' | 'key' | 'choice'>,
  exclusions: SaveAlternativeExclusions,
  registerAlternative: (choice: ArtifactChoice, nextExclusions: SaveAlternativeExclusions) => string,
): unknown {
  if (isQuotaExceededError(error)) {
    void capabilities.refreshStorageEstimate()
    const caps = capabilities.value
    if (caps === undefined) return error
    const nextExclusions: SaveAlternativeExclusions = Object.freeze({ ...exclusions, opfs: 'quota' })
    // An estimate can stay stale. Exclude OPFS for this retry chain and prefer the user's chosen format.
    const planned = planOffersWithExclusions(request, caps, nextExclusions)
    if (planned.kind !== 'ready') return error
    const choice = [planned.offers.primary, ...planned.offers.alternatives].find(
      candidate => candidate.artifactKind === request.choice.artifactKind,
    ) ?? planned.offers.primary
    const attemptId = registerAlternative(choice, nextExclusions)
    return new SaveAlternativeError(attemptId, 'resumable-storage-full', choice, error)
  }
  if (error instanceof NativeOutputInitializationError && classifyNativeError(error) === 'not_supported') {
    capabilities.markOpfsUnsupported()
    const caps = capabilities.value
    if (caps === undefined) return error
    // The active shortcut can differ from the current draft. Replan its source, not the failed ZIP's byte count.
    const nextExclusions: SaveAlternativeExclusions = Object.freeze({ ...exclusions, opfs: 'unsupported' })
    const planned = planOffersWithExclusions(request, caps, nextExclusions)
    if (planned.kind === 'unavailable') return new SaveUnavailableError(planned.reason)
  }
  return error
}

interface PendingSaveAlternative {
  readonly attemptId: string
  readonly request: DownloadLaunchRequest
  readonly choice: ArtifactChoice
  readonly callbacks: SessionRunCallbacks | undefined
  readonly exclusions: SaveAlternativeExclusions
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
  readonly reportError: (error: unknown) => void
  readonly dispatchAsyncError: (error: unknown, custom?: (error: unknown) => void) => void
}

/**
 * Owns fresh download activation, synchronous directory-picker orchestration,
 * pre-activation failure reconciliation, and the single-slot pending `save-alternative`
 * retry state so UI snapshots stay pure data without nested retry closures.
 */
export class DownloadLauncher {
  readonly #options: DownloadLauncherOptions
  #pickerAttempt = 0
  #nextAlternativeId = 0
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

  clearPendingAlternative(): boolean {
    if (this.#pendingAlternative === null) return false
    this.#pendingAlternative = null
    return true
  }

  launch(
    request: DownloadLaunchRequest,
    callbacks: SessionRunCallbacks | undefined,
    reportSyncPickerError: boolean,
  ): LaunchOutcome {
    return this.#launchWithExclusions(request, callbacks, reportSyncPickerError, EMPTY_EXCLUSIONS)
  }

  /**
   * Synchronously invokes the pending alternative's launch path so FSA directory pickers
   * preserve browser transient user activation inside the user's click handler.
   */
  retryAlternative(attemptId: string): boolean {
    const pending = this.#takePendingAlternative(attemptId)
    if (pending === null) return false
    if (this.#options.isDisposed() || this.#options.currentJoinedShare() !== pending.request.joined) {
      this.#options.publish()
      return false
    }
    const blocked = this.#options.startBlockedReason()
    if (blocked !== null) {
      this.#options.publish()
      this.#options.dispatchAsyncError(new ReceiveBlockedError(blocked), pending.callbacks?.onAsyncError)
      return false
    }
    const launched = this.#launchWithExclusions(
      { ...pending.request, choice: pending.choice },
      pending.callbacks,
      false,
      pending.exclusions,
    )
    if (launched.kind === 'failed') {
      this.#options.dispatchAsyncError(launched.error, pending.callbacks?.onAsyncError)
      return false
    }
    return launched.kind === 'started' || launched.kind === 'waiting-picker'
  }

  #registerPendingAlternative(
    request: DownloadLaunchRequest,
    choice: ArtifactChoice,
    callbacks: SessionRunCallbacks | undefined,
    exclusions: SaveAlternativeExclusions,
  ): string {
    const attemptId = `save-alt-${++this.#nextAlternativeId}`
    this.#pendingAlternative = Object.freeze({ attemptId, request, choice, callbacks, exclusions })
    return attemptId
  }

  #takePendingAlternative(attemptId: string): PendingSaveAlternative | null {
    if (this.#pendingAlternative === null || this.#pendingAlternative.attemptId !== attemptId) return null
    const pending = this.#pendingAlternative
    this.#pendingAlternative = null
    return pending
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

  #launchWithExclusions(
    request: DownloadLaunchRequest,
    callbacks: SessionRunCallbacks | undefined,
    reportSyncPickerError: boolean,
    exclusions: SaveAlternativeExclusions,
  ): LaunchOutcome {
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
    this.#pendingAlternative = null
    let pickedFolder: Promise<DirectoryPickerResult> | undefined
    if (kind === 'waiting-picker') {
      const picker = this.#startPicker(request.choice.choiceId)
      if (picker.kind === 'rejected') {
        const error = this.#releaseRejectedPicker(token, picker, request, callbacks, exclusions)
        if (error === undefined) return Object.freeze({ kind: 'cancelled' })
        if (reportSyncPickerError) this.#options.reportError(error)
        return Object.freeze({ kind: 'failed', error })
      }
      pickedFolder = picker.result
    }
    this.#options.publish()
    void this.#executeNewDownload(request, token, pickedFolder, callbacks, exclusions)
    return Object.freeze({ kind: kind === 'waiting-picker' ? 'waiting-picker' : 'started' })
  }

  #releaseRejectedPicker(
    token: symbol,
    result: DirectoryPickerRejection,
    request: DownloadLaunchRequest,
    callbacks: SessionRunCallbacks | undefined,
    exclusions: SaveAlternativeExclusions,
  ): unknown {
    if (!this.#options.execution.releaseTransferIfOwned(token)) return
    const { error, capabilitiesChanged } = reconcileDirectoryPickerRejection(
      result,
      this.#options.capabilities,
      request,
      exclusions,
      (choice, nextExclusions) => this.#registerPendingAlternative(request, choice, callbacks, nextExclusions),
    )
    if (!capabilitiesChanged) this.#options.publish()
    return error
  }

  async #executeNewDownload(
    request: DownloadLaunchRequest,
    token: symbol,
    pickedFolder: Promise<DirectoryPickerResult> | undefined,
    callbacks: SessionRunCallbacks | undefined,
    exclusions: SaveAlternativeExclusions,
  ): Promise<void> {
    let parentHandle: FileSystemDirectoryHandle | undefined
    if (pickedFolder !== undefined) {
      const result = await pickedFolder
      if (result.kind === 'rejected') {
        const error = this.#releaseRejectedPicker(token, result, request, callbacks, exclusions)
        if (error !== undefined) this.#options.dispatchAsyncError(error, callbacks?.onAsyncError)
        return
      }
      if (!this.#options.execution.transitionToOpening(token)) return
      parentHandle = result.handle
      if (!this.#options.capabilities.markDirectoryPickerSelected()) this.#options.publish()
    }
    await this.#options.storage.run(access =>
      this.#openDownload(access, request, token, parentHandle, callbacks, exclusions))
  }

  async #openDownload(
    access: ReceiveStoreAccess,
    request: DownloadLaunchRequest,
    token: symbol,
    parentHandle: FileSystemDirectoryHandle | undefined,
    callbacks: SessionRunCallbacks | undefined,
    exclusions: SaveAlternativeExclusions,
  ): Promise<void> {
    if (!this.#options.execution.ownsTransfer(token)) return
    // Re-check terminal connection state after async picker resolution so we never
    // reserve empty disk placeholders or failed IDB records for a dead session.
    const terminal = this.#options.connectionBlock()
    if (terminal !== null) {
      this.#releaseFailedOpen(token, new ReceiveBlockedError(terminal), callbacks?.onAsyncError)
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
      const reported = choice.backend === 'opfs'
        ? reconcileOpfsOpenFailure(
            error,
            this.#options.capabilities,
            request,
            exclusions,
            (alternative, nextExclusions) =>
              this.#registerPendingAlternative(request, alternative, callbacks, nextExclusions),
          )
        : error
      this.#releaseFailedOpen(token, reported, callbacks?.onAsyncError)
      return
    }
    if (!this.#options.execution.ownsTransfer(token)) return this.#options.sessions.closeUnactivated(session)
    // A stop can precede persistence of a new reservation, before a share scan can see it.
    const blockedAfterOpen = this.#options.connectionBlock()
    if (blockedAfterOpen !== null) {
      await this.#options.sessions.closeUnactivated(session)
      this.#releaseFailedOpen(token, new ReceiveBlockedError(blockedAfterOpen), callbacks?.onAsyncError)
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
      ...(callbacks === undefined ? {} : { callbacks }),
    })
  }

  #releaseFailedOpen(token: symbol, error: unknown, customErrorHandler?: (error: unknown) => void): void {
    if (!this.#options.execution.releaseTransferIfOwned(token)) return
    this.#options.publish()
    if (error !== undefined) this.#options.dispatchAsyncError(error, customErrorHandler)
  }
}
