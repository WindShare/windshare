import type { ArtifactChoice, SaveBackendKind } from '../../output/model'
import {
  planArtifactOffers,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
  type OutputSessionHandle,
  type StartBackendTaskInput,
} from '../../output/backends/contract'
import type { DirectoryPickerRejection } from '../../output/backends/directory-picker'
import { openNewFSASession } from '../../output/backends/fsa'
import { browserOPFSEnvironment, openNewOPFSSession, type OPFSEnvironment } from '../../output/backends/opfs'
import { openPortableSession } from '../../output/backends/portable'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { NativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError, type NativeErrorClass } from '../../transfer/fault'
import { createTaskId, selectionForResume } from '../../transfer/selection'
import { initialReceiveState } from '../../transfer/state'
import type { DownloadLaunchRequest, SaveAlternativeReason } from './contracts'
import type { ReceiveStoreAccess } from './receive-storage'
import { SaveUnavailableError } from './single-file'

export function newDownloadTask(request: DownloadLaunchRequest): StartBackendTaskInput {
  const { joined, choice, spec, selection, key } = request
  const taskId = createTaskId()
  // History identifies the browser's output. Replay and source matching still use the original selection.
  const display = choice.singleFileArchive === undefined ? request.display : Object.freeze({
    objectLabel: choice.singleFileArchive.label,
    createdAtMilliseconds: request.display?.createdAtMilliseconds ?? Date.now(),
  })
  return Object.freeze({
    taskId, selectionKey: key, artifact: choice.artifact, lifecycle: initialReceiveState(taskId),
    ...(joined.recoveryScope === undefined ? {} : { recoveryScope: joined.recoveryScope }),
    selection: choice.resumeSupport === 'none' ? spec : selectionForResume(spec, selection),
    ...(display === undefined ? {} : { display }),
  })
}

export interface OpenNewOutputSessionInput extends ReceiveStoreAccess {
  readonly signal: AbortSignal
  readonly backend: SaveBackendKind
  readonly task: StartBackendTaskInput
  readonly parentHandle: FileSystemDirectoryHandle | undefined
  readonly windowPort: BrowserOutputWindow
  readonly opfsEnv?: OPFSEnvironment
  readonly outputTrace?: OutputTraceSource
}

export async function openNewOutputSession(input: OpenNewOutputSessionInput): Promise<OutputSessionHandle> {
  const diagnostics = input.outputTrace === undefined
    ? undefined
    : Object.freeze({ backend: diagnosticBackendName(input.backend), trace: input.outputTrace })
  const locks = input.windowPort.navigator?.locks

  if (input.backend === 'portable') {
    const store = await input.openStoreOptional()
    input.signal.throwIfAborted()
    return openPortableSession({
      task: input.task,
      windowPort: input.windowPort,
      ...(store === undefined ? {} : { store }),
      ...(diagnostics === undefined ? {} : { diagnostics }),
    })
  }

  const store = await input.requireStore()
  input.signal.throwIfAborted()
  if (input.backend === 'fsa') {
    if (input.parentHandle === undefined) {
      throw new DOMException('No folder was selected', 'AbortError')
    }
    return openNewFSASession({
      task: input.task,
      parentHandle: input.parentHandle,
      store,
      ...(locks === undefined ? {} : { locks }),
      ...(diagnostics === undefined ? {} : { diagnostics }),
    })
  }

  const opfsEnv = input.opfsEnv ?? browserOPFSEnvironment(input.windowPort.navigator?.storage, locks)
  return openNewOPFSSession({
    task: input.task,
    store,
    env: opfsEnv,
    windowPort: input.windowPort,
    ...(diagnostics === undefined ? {} : { diagnostics }),
  })
}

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
  readonly reason: SaveAlternativeReason
  readonly choice: ArtifactChoice
  readonly retry: () => void

  constructor(
    reason: SaveAlternativeReason,
    choice: ArtifactChoice,
    retry: () => void,
    cause?: unknown,
  ) {
    super(
      reason === 'folder-picker-unavailable'
        ? 'Folder picker is unavailable for this download'
        : 'Insufficient browser storage for resumable download',
      cause === undefined ? undefined : { cause },
    )
    this.name = 'SaveAlternativeError'
    this.reason = reason
    this.choice = choice
    this.retry = retry
  }
}

export interface DirectoryPickerReconciliation {
  readonly error: unknown
  readonly capabilitiesChanged: boolean
}

/**
 * Reconciles a rejected directory picker attempt without silently starting another format:
 * - Normal cancellation (`abort`) clears activation with no error or capability change.
 * - Permission denials (`NotAllowedError`), `SecurityError`, and unexpected faults (`other`)
 *   preserve their native error semantics without demoting direct folder saving.
 * - Deterministic host incapability (`unsupported`, or `immediate-abort` on a host with an
 *   unverified directory picker) disables cached FSA support and surfaces either a one-click
 *   non-FSA alternative or the resulting `SaveUnavailableError` annotated with picker context.
 * - Ambiguous `immediate-abort` on standard hosts leaves capabilities untouched so desktop
 *   sessions are never poisoned, offering a one-off non-FSA alternative only when one fits.
 */
export function reconcileDirectoryPickerRejection(
  rejection: DirectoryPickerRejection,
  capabilities: DirectoryPickerFailureCapabilities,
  request: Pick<DownloadLaunchRequest, 'shape' | 'key'>,
  retry: (choice: ArtifactChoice) => void,
): DirectoryPickerReconciliation {
  if (rejection.reason === 'abort') return Object.freeze({ error: undefined, capabilitiesChanged: false })
  if (rejection.reason === 'other') return Object.freeze({ error: rejection.error, capabilitiesChanged: false })

  const deterministic =
    rejection.reason === 'unsupported' ||
    capabilities.value?.directoryPicker === 'unverified'

  const capabilitiesChanged = deterministic
    ? capabilities.markDirectoryPickerUnavailable(classifyNativeError(rejection.error))
    : false

  const caps = capabilities.value
  if (caps === undefined) {
    return Object.freeze({
      error: rejection.reason === 'immediate-abort' ? undefined : rejection.error,
      capabilitiesChanged,
    })
  }

  const offers = planArtifactOffers({
    epoch: 0n,
    selectionKey: request.key,
    shape: request.shape,
    capabilities: { ...caps, directoryPicker: 'unavailable' },
  })
  if (offers.kind === 'ready') {
    return Object.freeze({
      error: new SaveAlternativeError(
        'folder-picker-unavailable',
        offers.primary,
        () => retry(offers.primary),
        rejection.error,
      ),
      capabilitiesChanged,
    })
  }
  if (deterministic && offers.kind === 'unavailable') {
    return Object.freeze({
      error: new SaveUnavailableError(offers.reason, { trigger: 'folder-picker-unavailable' }),
      capabilitiesChanged,
    })
  }
  return Object.freeze({ error: undefined, capabilitiesChanged })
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
  retry: (choice: ArtifactChoice) => void,
): unknown {
  if (isQuotaExceededError(error)) {
    void capabilities.refreshStorageEstimate()
    const caps = capabilities.value
    if (caps === undefined) return error
    // An estimate can stay stale. Exclude OPFS only for this retry and prefer the user's chosen format.
    const offers = planArtifactOffers({
      epoch: 0n, selectionKey: request.key, shape: request.shape, capabilities: { ...caps, opfs: false },
    })
    if (offers.kind !== 'ready') return error
    const choice = [offers.primary, ...offers.alternatives].find(
      candidate => candidate.artifactKind === request.choice.artifactKind,
    ) ?? offers.primary
    return new SaveAlternativeError('resumable-storage-full', choice, () => retry(choice), error)
  }
  if (error instanceof NativeOutputInitializationError && classifyNativeError(error) === 'not_supported') {
    capabilities.markOpfsUnsupported()
    const caps = capabilities.value
    if (caps === undefined) return error
    // The active shortcut can differ from the current draft. Replan its source, not the failed ZIP's byte count.
    const offers = planArtifactOffers({ epoch: 0n, selectionKey: request.key, shape: request.shape, capabilities: caps })
    if (offers.kind === 'unavailable') return new SaveUnavailableError(offers.reason)
  }
  return error
}

export async function closeOutputSession(session: OutputSessionHandle, trace: OutputTraceSource | undefined): Promise<void> {
  try {
    await session.close()
  } catch (error) {
    emitOutputTrace(trace, 'settlement', {
      task_id: session.taskId, backend: diagnosticBackendName(session.backend),
      transition: 'close_failed', error_class: classifyNativeError(error),
    })
  }
}

/**
 * Undoes an opened session's reservation or reopen transition when startup aborts
 * before `TransferJob` activation, always releasing handles and the task lock afterward.
 */
export async function closeUnactivatedOutputSession(
  session: OutputSessionHandle,
  trace: OutputTraceSource | undefined,
): Promise<void> {
  try {
    await session.rollbackUnactivated()
  } catch (error) {
    emitOutputTrace(trace, 'settlement', {
      task_id: session.taskId, backend: diagnosticBackendName(session.backend),
      transition: 'rollback_failed', error_class: classifyNativeError(error),
    })
  } finally {
    await closeOutputSession(session, trace)
  }
}
