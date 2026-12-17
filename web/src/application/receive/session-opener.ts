import type { SaveBackendKind } from '../../output/model'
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
import { NativeOutputInitializationError } from '../../output/native-object/errors'
import { classifyNativeError, isQuotaExceededError } from '../../transfer/fault'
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

/**
 * Reconciles cached OPFS capabilities after a zero-write `openNewOutputSession` failure:
 * - Quota failures refresh storage estimates so offers converge to `storage-full`.
 * - Deterministic `NotSupportedError` clears cached OPFS support without silently switching
 *   backends, surfacing `SaveUnavailableError` only when no browser destination remains.
 * - Transient or ambiguous failures (`dom_unknown`, locks, aborts) leave capabilities intact.
 */
export function reconcileOpfsOpenFailure(
  error: unknown,
  capabilities: OpfsOpenFailureCapabilities,
  estimatedBytes: bigint | undefined,
): unknown {
  if (isQuotaExceededError(error)) {
    void capabilities.refreshStorageEstimate()
    return error
  }
  if (error instanceof NativeOutputInitializationError && classifyNativeError(error) === 'not_supported') {
    capabilities.markOpfsUnsupported()
    return unavailableAfterOpfsDowngrade(capabilities.value, estimatedBytes) ?? error
  }
  return error
}

function unavailableAfterOpfsDowngrade(
  caps: BrowserOutputCapabilities | undefined,
  estimatedBytes: bigint | undefined,
): SaveUnavailableError | undefined {
  if (caps === undefined || caps.fsa) return undefined
  if (!caps.portable) return new SaveUnavailableError('no-safe-destination')
  if (estimatedBytes !== undefined && estimatedBytes > PORTABLE_MAX_BYTES) {
    return new SaveUnavailableError('portable-limit-exceeded')
  }
  return undefined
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
