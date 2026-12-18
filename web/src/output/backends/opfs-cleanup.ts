import { classifyNativeError } from '../../transfer/fault'
import { emitOutputTrace, type OutputTraceSource } from '../diagnostics'
import type { NativeObjectIO } from '../native-object/contracts'
import type { ReceiveStore } from '../store/database'
import type { ReceiveFileRecord, ReceiveTaskRecord } from '../store/types'
import { completedZipTailOffset, hasCompletedZipFile } from './opfs-settlement'

export const OPFS_TASKS_DIRECTORY = 'windshare-tasks'

export async function persistStoppedOPFS(
  store: ReceiveStore,
  task: ReceiveTaskRecord,
  files: readonly ReceiveFileRecord[],
): Promise<void> {
  const unfinished = files.filter(file => file.status !== 'completed')
  await store.putTaskAndDeleteFiles(task, unfinished.map(file => file.id))
}

export async function removePrivateObject(directory: FileSystemDirectoryHandle, name: string): Promise<boolean> {
  try {
    await directory.removeEntry(name)
    return true
  } catch (error) {
    if (error instanceof DOMException && error.name === 'NotFoundError') return false
    throw error
  }
}

/** Only reclaim after the terminal record is durable so Discard can retry a failed unlink. */
export async function reclaimPrivateObject(
  directory: FileSystemDirectoryHandle,
  name: string,
  taskId: string,
  trace?: OutputTraceSource,
): Promise<void> {
  try {
    const removed = await removePrivateObject(directory, name)
    emitOutputTrace(trace, 'cleanup', {
      backend: 'origin_private', task_id: taskId, transition: 'completed', removed_files: Number(removed),
      cleanup_result: removed ? 'removed' : 'already_absent',
    })
  } catch (error) {
    emitOutputTrace(trace, 'cleanup', {
      backend: 'origin_private', task_id: taskId, transition: 'failed', error_class: classifyNativeError(error),
    })
  }
}

export async function truncateUnusedZipTail(
  io: Pick<NativeObjectIO, 'size' | 'truncate' | 'flush'>,
  files: readonly ReceiveFileRecord[],
  taskId: string,
  trace?: OutputTraceSource,
): Promise<bigint | undefined> {
  if (!hasCompletedZipFile(files)) return undefined
  const retainedEnd = completedZipTailOffset(files)
  try {
    const physicalSize = await io.size()
    if (retainedEnd >= physicalSize) {
      emitOutputTrace(trace, 'cleanup', { backend: 'origin_private', task_id: taskId, transition: 'no_unused_tail' })
      return undefined
    }
    await io.truncate(retainedEnd)
    await io.flush()
    emitOutputTrace(trace, 'cleanup', {
      backend: 'origin_private',
      task_id: taskId,
      transition: 'tail_truncated',
      reclaimed_bytes: String(physicalSize - retainedEnd),
      retained_bytes: String(retainedEnd),
    })
    return retainedEnd
  } catch (error) {
    emitOutputTrace(trace, 'cleanup', {
      backend: 'origin_private',
      task_id: taskId,
      transition: 'tail_truncate_failed',
      error_class: classifyNativeError(error),
    })
    return undefined
  }
}
