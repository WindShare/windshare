import type { SaveBackendKind } from '../../output/model'
import type {
  BrowserOutputWindow,
  OutputSessionHandle,
  StartBackendTaskInput,
} from '../../output/backends/contract'
import { openNewFSASession } from '../../output/backends/fsa'
import { browserOPFSEnvironment, openNewOPFSSession, type OPFSEnvironment } from '../../output/backends/opfs'
import { openPortableSession } from '../../output/backends/portable'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { classifyNativeError } from '../../transfer/fault'
import { createTaskId, selectionForResume } from '../../transfer/selection'
import { initialReceiveState } from '../../transfer/state'
import type { DownloadLaunchRequest } from './contracts'
import type { ReceiveStoreAccess } from './receive-storage'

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
