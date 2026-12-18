import { classifyNativeError } from '../../transfer/fault'
import { transitionReceiveState } from '../../transfer/state'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../diagnostics'
import type { ReceiveStore } from '../store/database'
import { summarizeStoredTaskFiles, type ReceiveFileRecord, type ReceiveTaskRecord, type StoredTaskFileSummary } from '../store/types'
import { PARTIAL_ZIP_DETACH_MAX_BYTES } from '../zip/progressive-zip'
import { stoppedShareLifecycle } from './contract'
import { settleFSATerminalCleanup } from './fsa-cleanup'
import { ensureFSAPermission } from './fsa-reservation'
import type { OPFSEnvironment } from './opfs'
import { OPFS_TASKS_DIRECTORY, persistStoppedOPFS, reclaimPrivateObject, truncateUnusedZipTail } from './opfs-cleanup'
import { applySafeRenamedFields, collectSafeRenamedFromRecords } from './safe-name'

interface RetirementPorts {
  readonly store: ReceiveStore
  readonly opfs: () => OPFSEnvironment
  readonly trace?: OutputTraceSource
}

/** The caller holds the task lock through settlement. Persist the terminal state first so
 * a failed cleanup leaves a retriable Discard, never a resumable row pointing at deleted data. */
export async function settleStoppedShareTask(
  task: ReceiveTaskRecord,
  ports: RetirementPorts,
): Promise<ReceiveTaskRecord> {
  const { store, trace } = ports
  const { taskId, backend, target } = task
  if (backend === 'portable' || backend !== target.kind) {
    emitOutputTrace(trace, 'cleanup', { task_id: taskId, transition: 'skipped', reason: 'invalid_backend' })
    return task
  }
  const files = await store.listTaskFiles(taskId)
  const stored = summarizeStoredTaskFiles(files)
  const lifecycle = retiredLifecycle(task, stored)
  if (lifecycle === undefined) {
    emitOutputTrace(trace, 'cleanup', { task_id: taskId, transition: 'inconsistent_completion' })
    return task
  }
  const terminal = { ...task, lifecycle, updatedAt: Date.now() }
  const initialSafe = collectSafeRenamedFromRecords(task, files)
  const record = applySafeRenamedFields(terminal, initialSafe)
  if (target.kind === 'opfs') await persistStoppedOPFS(store, record, files)
  else await store.putTask(record)
  const diagnostics = { backend: diagnosticBackendName(backend), ...(trace === undefined ? {} : { trace }) }
  try {
    if (target.kind === 'opfs') {
      return await reclaimStoppedOPFS(record, files, stored, ports)
    } else if (target.kind === 'fsa' && (lifecycle.kind === 'failed' || lifecycle.kind === 'partial') && lifecycle.cleanupPending) {
      if (await ensureFSAPermission(target.parentHandle, false) !== 'granted') {
        emitOutputTrace(trace, 'cleanup', { task_id: taskId, backend: diagnostics.backend, transition: 'permission_denied' })
        return record
      }
      const rootHandle = target.singleFile
        ? target.parentHandle
        : await target.parentHandle.getDirectoryHandle(target.reservedName)
      return await settleFSATerminalCleanup({
        record: { ...record, target }, rootHandle, files, initialSafe, store, diagnostics, directories: [],
      })
    }
    emitOutputTrace(trace, 'cleanup', { task_id: taskId, backend: diagnostics.backend, transition: 'not_needed' })
  } catch (error) {
    emitOutputTrace(trace, 'cleanup', {
      backend: diagnostics.backend, task_id: taskId, transition: 'deferred', error_class: classifyNativeError(error),
    })
  }
  return record
}

function retiredLifecycle(task: ReceiveTaskRecord, stored: StoredTaskFileSummary) {
  const { target, lifecycle } = task
  if (target.kind === 'portable') return undefined
  // OPFS commits a single file and its ready-to-save row atomically. Never unlink a
  // sealed result or discard reported completions if the durable rows disagree.
  if (lifecycle.kind === 'paused' && lifecycle.completedFiles > stored.completedFiles) return undefined
  if (target.kind === 'opfs' && (target.sealedSize !== undefined || (!target.isZip && stored.completedFiles > 0n))) {
    return undefined
  }
  if (target.kind === 'fsa' && target.singleFile && stored.completedFiles > 0n) {
    return transitionReceiveState(lifecycle, {
      kind: 'saved', savedFiles: stored.completedFiles, savedBytes: stored.completedBytes,
    })
  }
  return stoppedShareLifecycle(lifecycle, target.kind, stored)
}

async function reclaimStoppedOPFS(
  record: ReceiveTaskRecord,
  files: readonly ReceiveFileRecord[],
  stored: StoredTaskFileSummary,
  ports: RetirementPorts,
): Promise<ReceiveTaskRecord> {
  const { target, taskId, lifecycle } = record
  if (target.kind !== 'opfs') return record
  const { store, trace } = ports
  // Large partial exports retain live File slices even after the download handoff releases the lock.
  if (lifecycle.kind === 'partial' && (stored.completedBytes > PARTIAL_ZIP_DETACH_MAX_BYTES || !stored.hasUnfinished)) {
    emitOutputTrace(trace, 'cleanup', {
      backend: 'origin_private', task_id: taskId, transition: 'skipped',
      reason: stored.hasUnfinished ? 'preserve_zip_export' : 'no_unfinished_entries',
    })
    return record
  }
  const env = ports.opfs()
  const directory = await (await env.getRootDirectory()).getDirectoryHandle(OPFS_TASKS_DIRECTORY)
  if (lifecycle.kind === 'failed') {
    await reclaimPrivateObject(directory, target.objectName, taskId, trace)
    return record
  }
  await directory.getFileHandle(target.objectName)
  const io = await env.openNativeObject({ directoryName: OPFS_TASKS_DIRECTORY, objectName: target.objectName })
  try {
    const allocatedLength = await truncateUnusedZipTail(io, files, taskId, trace)
    if (allocatedLength === undefined) return record
    const truncated = { ...record, target: { ...target, allocatedLength } }
    await store.putTask(truncated)
    return truncated
  } finally {
    await io.close()
  }
}
