import type { FrozenSelectionPolicy } from '../../catalog/selection'
import type { ArtifactChoice, ReceiveOperationDisplay, SaveBackendKind } from '../../output/model'
import {
  PORTABLE_MAX_BYTES,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
  type OutputSessionHandle,
  type StartBackendTaskInput,
} from '../../output/backends/contract'
import { openNewFSASession } from '../../output/backends/fsa'
import { browserOPFSEnvironment, openNewOPFSSession, type OPFSEnvironment } from '../../output/backends/opfs'
import { openPortableSession } from '../../output/backends/portable'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { isPermanentNativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError, type NativeErrorClass } from '../../transfer/fault'
import { createTaskId, selectionForResume, type SelectionSpec } from '../../transfer/selection'
import { initialReceiveState, type ReceiveLifecycleState } from '../../transfer/state'
import type { ReceiveStoreAccess } from './receive-storage'
import { SaveUnavailableError } from './single-file'

export interface OpenNewOutputSessionInput extends ReceiveStoreAccess {
  readonly signal: AbortSignal
  readonly backend: SaveBackendKind
  readonly task: StartBackendTaskInput
  readonly parentHandle: FileSystemDirectoryHandle | undefined
  readonly windowPort: BrowserOutputWindow
  readonly opfsEnv?: OPFSEnvironment
  readonly outputTrace?: OutputTraceSource
}

export interface CapabilityFallbackPort {
  readonly value: BrowserOutputCapabilities | undefined
  markOpfsUnavailable(errorClass: NativeErrorClass): void
  refreshStorageEstimate(): Promise<void>
}

export interface OpenNewOutputSessionWithFallbackInput extends OpenNewOutputSessionInput {
  readonly openSession?: (input: OpenNewOutputSessionInput) => Promise<OutputSessionHandle>
  readonly portableSelection: SelectionSpec
  readonly estimatedBytes?: bigint
  readonly capabilities: CapabilityFallbackPort
  readonly canStartFallback: () => boolean
}

export interface OpenedOutputSessionAttempt {
  readonly session: OutputSessionHandle
  readonly initialLifecycle: ReceiveLifecycleState
}

export function createStartBackendTaskInput(input: Readonly<{
  choice: ArtifactChoice
  spec: SelectionSpec
  selection: FrozenSelectionPolicy
  key: string
  display: ReceiveOperationDisplay | undefined
}>): StartBackendTaskInput {
  const taskId = createTaskId()
  return Object.freeze({
    taskId,
    selectionKey: input.key,
    artifact: input.choice.artifact,
    lifecycle: initialReceiveState(taskId),
    selection: input.choice.resumeSupport === 'none'
      ? input.spec
      : selectionForResume(input.spec, input.selection),
    ...(input.display === undefined ? {} : { display: input.display }),
  })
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

/**
 * Opens a new output session and transparently falls back from OPFS to portable when
 * zero-write OPFS initialization reveals an unsupported sync-handle runtime (e.g. legacy
 * async Safari handles or broken WebKit backends) for selections within the portable cap.
 */
export async function openNewOutputSessionWithFallback(
  input: OpenNewOutputSessionWithFallbackInput,
): Promise<OpenedOutputSessionAttempt | undefined> {
  const openSession = input.openSession ?? openNewOutputSession
  try {
    const session = await openSession(input)
    return Object.freeze({ session, initialLifecycle: input.task.lifecycle })
  } catch (error) {
    return recoverFromOPFSOpenFailure(input, openSession, error)
  }
}

async function recoverFromOPFSOpenFailure(
  input: OpenNewOutputSessionWithFallbackInput,
  openSession: (input: OpenNewOutputSessionInput) => Promise<OutputSessionHandle>,
  error: unknown,
): Promise<OpenedOutputSessionAttempt | undefined> {
  if (input.backend !== 'opfs') throw error
  if (isQuotaExceededError(error)) {
    void input.capabilities.refreshStorageEstimate()
    throw error
  }
  if (!isPermanentNativeOutputInitializationError(error)) throw error

  const errorClass = classifyNativeError(error)
  input.capabilities.markOpfsUnavailable(errorClass)
  const caps = input.capabilities.value
  if (!canFallbackToPortable(caps, input.estimatedBytes)) {
    throw unavailableFallbackError(caps, input.estimatedBytes, error)
  }
  return openPortableFallbackSession(input, openSession, errorClass)
}

function canFallbackToPortable(
  caps: BrowserOutputCapabilities | undefined,
  estimatedBytes: bigint | undefined,
): boolean {
  return caps?.portable === true && estimatedBytes !== undefined && estimatedBytes <= PORTABLE_MAX_BYTES
}

function unavailableFallbackError(
  caps: BrowserOutputCapabilities | undefined,
  estimatedBytes: bigint | undefined,
  originalError: unknown,
): unknown {
  if (caps === undefined || caps.fsa) return originalError
  const reason = caps.portable && (estimatedBytes ?? 0n) > PORTABLE_MAX_BYTES
    ? 'portable-limit-exceeded'
    : 'no-safe-destination'
  return new SaveUnavailableError(reason)
}

async function openPortableFallbackSession(
  input: OpenNewOutputSessionWithFallbackInput,
  openSession: (input: OpenNewOutputSessionInput) => Promise<OutputSessionHandle>,
  errorClass: NativeErrorClass,
): Promise<OpenedOutputSessionAttempt | undefined> {
  input.signal.throwIfAborted()
  if (!input.canStartFallback()) return undefined
  const fallbackTaskId = createTaskId()
  const fallbackLifecycle = initialReceiveState(fallbackTaskId)
  emitOutputTrace(input.outputTrace, 'output_reservation', {
    backend: 'origin_private',
    task_id: input.task.taskId,
    fallback_task_id: fallbackTaskId,
    transition: 'fallback_portable',
    error_class: errorClass,
  })
  const fallbackTask: StartBackendTaskInput = Object.freeze({
    taskId: fallbackTaskId,
    selectionKey: input.task.selectionKey,
    selection: input.portableSelection,
    artifact: input.task.artifact,
    lifecycle: fallbackLifecycle,
    ...(input.task.display === undefined ? {} : { display: input.task.display }),
  })
  const session = await openSession({
    ...input,
    backend: 'portable',
    parentHandle: undefined,
    task: fallbackTask,
  })
  return Object.freeze({ session, initialLifecycle: fallbackLifecycle })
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
