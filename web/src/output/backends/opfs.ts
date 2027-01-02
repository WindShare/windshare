import type { ByteRange } from '../../content/geometry'
import { classifyNativeError, storagePauseReason } from '../../transfer/fault'
import type { SettledTransferJobResult } from '../../transfer/job'
import type {
  CompletedOutputFile,
  TransferDirectoryRequest,
  TransferFileRequest,
  TransferOutputFile,
  TransferOutputSession,
} from '../../transfer/output-port'
import { transitionReceiveState } from '../../transfer/state'
import { emitOutputTrace, type OutputDiagnosticsPorts } from '../diagnostics'
import {
  OPFS_TASKS_DIRECTORY, persistStoppedOPFS, planZipTailCleanup, reclaimPrivateObject, removePrivateObject, truncateUnusedZipTail,
} from './opfs-cleanup'
import { openNativeObject } from '../native-object/client'
import type { NativeObjectFactory } from '../native-object/contracts'
import { ObjectCheckpointCoordinator } from '../native-object/coordinator'
import type { ReceiveStore } from '../store/database'
import { acquireTaskLock, type TaskLock } from '../store/tab-lock'
import {
  fileRecordId,
  fromRangeTuples,
  hasUnfinishedCheckpoints,
  summarizeStoredTaskFiles,
  toRangeTuples,
  type OPFSTargetRecord,
  type ReceiveFileRecord,
  type ReceiveTaskRecord,
} from '../store/types'
import { hasZipLayout, survivingZipCoverage } from '../zip/stored-members'
import { preparePartialZipExport, ProgressiveZipWriter } from '../zip/progressive-zip'
import {
  artifactDownloadMediaType,
  triggerBrowserDownload,
  type BrowserDownloadWindow,
} from './browser-handoff'
import {
  MISSING_COMMITTED_FILE_MESSAGE,
  beginDownloadAttempt,
  canReopenPersistedState,
  loadLockedReopenableTask,
  mergeSourceOmittedEntries,
  resolveZipEntryPath,
  resolveZipFilePath,
  restoreReopenedTaskRecord,
  type OutputSessionHandle,
  type StartBackendTaskInput,
} from './contract'
import {
  canSealZip,
  completedOPFSTaskRecord,
  nextOPFSIncompleteLifecycle,
  publishCompletedOPFSTask,
  readyToSaveLifecycle,
  survivingFileCoverage,
  type IncompleteOPFSJobStatus,
} from './opfs-settlement'

export { OPFS_TASKS_DIRECTORY } from './opfs-cleanup'
const OPFS_MAX_CONCURRENT_FILES = 4
const OPFS_CHECKPOINT_INTERVAL_BYTES = 16n * 1024n * 1024n
const OPFS_CHECKPOINT_INTERVAL_MS = 10_000

type OPFSReservationStage =
  | 'lock'
  | 'load_task'
  | 'directory'
  | 'file_handle'
  | 'native_open'
  | 'zip_open'
  | 'transition'
  | 'store'

export interface OPFSEnvironment {
  readonly getRootDirectory: () => Promise<FileSystemDirectoryHandle>
  readonly openNativeObject: NativeObjectFactory
  readonly locks?: LockManager
}

export function browserOPFSEnvironment(
  storage: StorageManager | undefined = globalThis.navigator?.storage,
  locks: LockManager | undefined = globalThis.navigator?.locks,
): OPFSEnvironment {
  if (typeof storage?.getDirectory !== 'function') {
    throw new DOMException('Origin Private File System is unavailable', 'NotSupportedError')
  }
  return Object.freeze({
    getRootDirectory: () => storage.getDirectory(),
    // Dedicated Workers always resolve OPFS paths from the origin's `navigator.storage`;
    // tests substituting a custom storage double must construct an explicit `OPFSEnvironment`.
    openNativeObject,
    ...(locks === undefined ? {} : { locks }),
  })
}

async function openTasksDirectory(env: OPFSEnvironment, create = false): Promise<FileSystemDirectoryHandle> {
  const root = await env.getRootDirectory()
  return root.getDirectoryHandle(OPFS_TASKS_DIRECTORY, { create })
}

interface OPFSSessionPorts {
  readonly store: ReceiveStore
  readonly env: OPFSEnvironment
  readonly windowPort: BrowserDownloadWindow
  readonly diagnostics?: OutputDiagnosticsPorts
}

export function openNewOPFSSession(
  input: OPFSSessionPorts & { readonly task: StartBackendTaskInput },
): Promise<OutputSessionHandle> {
  const { task } = input
  const target: OPFSTargetRecord = {
    kind: 'opfs', objectName: `${task.taskId}.part`, fileName: task.artifact.name,
    allocatedLength: 0n,
    ...(task.artifact.kind === 'zip-archive'
      ? { isZip: true, zipPayloadAccess: 'private' }
      : { isZip: false }),
  }
  const record: ReceiveTaskRecord = {
    taskId: task.taskId, shareInstance: task.selection.shareInstance, selectionKey: task.selectionKey,
    ...(task.recoveryScope === undefined ? {} : { recoveryScope: task.recoveryScope }),
    selection: task.selection, artifact: task.artifact, backend: 'opfs', lifecycle: task.lifecycle, target,
    ...(task.display === undefined ? {} : {
      display: { ...task.display, destinationLabel: { kind: 'browser-downloads' } },
    }),
    updatedAt: Date.now(),
  }
  return openOPFSSession(input, record, false)
}

export function reopenOPFSSession(
  input: OPFSSessionPorts & { readonly task: ReceiveTaskRecord; readonly signal?: AbortSignal },
): Promise<OutputSessionHandle> {
  if (input.task.target.kind !== 'opfs') {
    return Promise.reject(new TypeError('Cannot reopen a non-OPFS task with the OPFS backend'))
  }
  return openOPFSSession(input, input.task, true, input.signal)
}

async function openOPFSSession(
  ports: OPFSSessionPorts, initialTask: ReceiveTaskRecord, reopened: boolean, signal?: AbortSignal,
): Promise<OutputSessionHandle> {
  let stage: OPFSReservationStage = 'lock'
  let lock: TaskLock | undefined
  let io: ObjectCheckpointCoordinator | undefined
  let directory: FileSystemDirectoryHandle | undefined
  let fileHandle: FileSystemFileHandle | undefined
  try {
    lock = await acquireTaskLock(initialTask.taskId, ports.env.locks)
    signal?.throwIfAborted()
    let task = initialTask
    if (reopened) {
      stage = 'load_task'
      task = await loadLockedReopenableTask(ports.store, initialTask.taskId, 'opfs', signal)
      signal?.throwIfAborted()
    }
    const target = task.target as OPFSTargetRecord
    stage = 'directory'
    directory = await openTasksDirectory(ports.env, true)
    signal?.throwIfAborted()
    stage = 'file_handle'
    fileHandle = await directory.getFileHandle(target.objectName, { create: true })
    signal?.throwIfAborted()
    stage = 'native_open'
    io = new ObjectCheckpointCoordinator({
      io: await ports.env.openNativeObject({ directoryName: OPFS_TASKS_DIRECTORY, objectName: target.objectName }),
      operationId: task.taskId,
      objectId: target.objectName,
    })
    signal?.throwIfAborted()
    let zip: ProgressiveZipWriter | undefined
    let singleFile: ReceiveFileRecord | undefined
    if (target.isZip) {
      stage = 'zip_open'
      zip = await ProgressiveZipWriter.open(task.taskId, ports.store, io, ports.diagnostics?.trace)
      signal?.throwIfAborted()
    } else if (reopened) {
      // The task lock makes the sole file row authoritative even before discovery or lease admission.
      stage = 'load_task'
      const [existing] = await ports.store.listTaskFiles(task.taskId)
      signal?.throwIfAborted()
      singleFile = existing
    }
    stage = 'transition'
    const record = beginDownloadAttempt(task)
    const session = new OPFSSessionHandle({
      ...ports, record, fileHandle, directory, io, zip, singleFile, reopened, lock,
      ...(reopened ? { reopenedFrom: task } : {}),
    })
    stage = 'store'
    await ports.store.putTask(record)
    emitOutputTrace(ports.diagnostics?.trace, reopened ? 'reopen' : 'output_reservation', {
      backend: 'origin_private', task_id: task.taskId, transition: reopened ? 'authorized' : 'acquired',
    })
    return session
  } catch (error) {
    // A successor holding the Web Lock must be able to acquire the exclusive SyncAccessHandle.
    await io?.close().catch(() => undefined)
    if (!reopened && directory !== undefined && fileHandle !== undefined) {
      await cleanupUncommittedOPFSObject(ports.store, directory, initialTask)
    }
    await lock?.release()
    emitOutputTrace(ports.diagnostics?.trace, reopened ? 'reopen' : 'output_reservation', {
      backend: 'origin_private',
      task_id: initialTask.taskId,
      transition: 'failed',
      stage,
      error_class: classifyNativeError(error),
    })
    throw error
  }
}

async function cleanupUncommittedOPFSObject(
  store: ReceiveStore,
  directory: FileSystemDirectoryHandle,
  task: ReceiveTaskRecord,
): Promise<void> {
  try {
    if (await store.getTask(task.taskId) === undefined) {
      await removePrivateObject(directory, (task.target as OPFSTargetRecord).objectName)
    }
  } catch { /* Preserve the opening error if storage itself is unavailable. */ }
}

/** Exports a completed retained OPFS task to the user's browser Downloads folder (works offline). */
export async function saveRetainedOPFSTask(
  task: ReceiveTaskRecord,
  store: ReceiveStore,
  env: OPFSEnvironment,
  windowPort: BrowserDownloadWindow,
  signal?: AbortSignal,
): Promise<ReceiveTaskRecord> {
  if (task.target.kind !== 'opfs') {
    throw new TypeError('Only OPFS tasks can be exported from browser storage')
  }
  const lock = await acquireTaskLock(task.taskId, env.locks)
  try {
    signal?.throwIfAborted()
    const current = await store.getTask(task.taskId)
    signal?.throwIfAborted()
    if (current === undefined) throw new DOMException('This download record no longer exists', 'NotFoundError')
    if (current.target.kind !== 'opfs') throw new TypeError('Only OPFS tasks can be exported from browser storage')
    const dir = await openTasksDirectory(env)
    const handle = await dir.getFileHandle(current.target.objectName)
    const file = await handle.getFile()
    if (BigInt(file.size) !== current.target.sealedSize) {
      throw new DOMException('Retained browser file is missing or incomplete', 'NotFoundError')
    }
    const mediaType = artifactDownloadMediaType(current.artifact.kind)
    signal?.throwIfAborted()
    triggerBrowserDownload(windowPort, file, current.target.fileName, mediaType)
    const nextLifecycle = transitionReceiveState(current.lifecycle, {
      kind: 'download-started',
      retained: true,
      fileName: current.target.fileName,
    })
    const updated: ReceiveTaskRecord = Object.freeze({
      ...current,
      lifecycle: nextLifecycle,
      updatedAt: Date.now(),
    })
    await store.putTask(updated)
    return updated
  } finally {
    await lock.release()
  }
}

/** The task lock serializes the handoff with both resume and automatic cleanup in other tabs. */
export async function exportPartialOPFSZip(
  taskId: string,
  ports: OPFSSessionPorts,
  signal?: AbortSignal,
): Promise<Blob> {
  const { store, env, windowPort, diagnostics } = ports
  const lock = await acquireTaskLock(taskId, env.locks)
  try {
    signal?.throwIfAborted()
    const current = await store.getTask(taskId)
    signal?.throwIfAborted()
    if (current === undefined) throw new DOMException('This download record no longer exists', 'NotFoundError')
    if (current.target.kind !== 'opfs' || !current.target.isZip) {
      throw new TypeError('Partial ZIP export requires a retained OPFS ZIP task')
    }
    const dir = await openTasksDirectory(env)
    signal?.throwIfAborted()
    const handle = await dir.getFileHandle(current.target.objectName)
    signal?.throwIfAborted()
    const file = await handle.getFile()
    signal?.throwIfAborted()
    const files = await store.listTaskFiles(current.taskId)
    const { blob, backing } = await preparePartialZipExport(file, files, signal === undefined ? undefined : { signal })
    const partialName = current.target.fileName.replace(/\.zip$/iu, '') + '-partial.zip'
    const context = { backend: 'origin_private', task_id: taskId, operation: 'partial_zip', backing }
    signal?.throwIfAborted()
    // Publish the protection before click: the page may close as soon as the browser takes over.
    // Terminal results can only be deleted explicitly and remain exportable even with a full store.
    const protect = backing === 'source-file' && current.target.zipPayloadAccess === 'private' &&
      canReopenPersistedState(current.lifecycle)
    if (protect) {
      await store.putTask({ ...current, target: { ...current.target, zipPayloadAccess: 'browser-shared' } })
    }
    try {
      signal?.throwIfAborted()
      triggerBrowserDownload(windowPort, blob, partialName, 'application/zip')
    } catch (error) {
      if (protect) await store.putTask(current).catch((rollbackError: unknown) => {
        emitOutputTrace(diagnostics?.trace, 'publication', {
          ...context, transition: 'rollback_failed', error_class: classifyNativeError(rollbackError),
        })
      })
      throw error
    }
    emitOutputTrace(diagnostics?.trace, 'publication', { ...context, transition: 'download_started' })
    return blob
  } finally {
    await lock.release()
  }
}

function isNotFound(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'NotFoundError'
}

export async function deleteOPFSTask(
  task: ReceiveTaskRecord,
  store: ReceiveStore,
  env: OPFSEnvironment,
  signal?: AbortSignal,
): Promise<void> {
  if (task.target.kind !== 'opfs') throw new TypeError('Only OPFS tasks own browser storage objects')
  const lock = await acquireTaskLock(task.taskId, env.locks)
  try {
    // A different tab may have changed the record between selection and lock acquisition.
    const current = await store.getTask(task.taskId)
    if (current === undefined) return
    if (current.backend !== 'opfs' || current.target.kind !== 'opfs' ||
        current.shareInstance !== task.shareInstance || current.target.objectName !== task.target.objectName) {
      throw new DOMException('The browser copy changed', 'InvalidStateError')
    }
    const dir = await openTasksDirectory(env).catch((error: unknown) => {
      if (isNotFound(error)) return undefined
      throw error
    })
    signal?.throwIfAborted()
    const removed = dir !== undefined && await removePrivateObject(dir, task.target.objectName)
    // Once deletion starts reclaiming bytes, finish removing the matching metadata.
    if (!removed) signal?.throwIfAborted()
    await store.deleteTask(task.taskId)
  } finally {
    await lock.release()
  }
}

class OPFSSessionHandle implements OutputSessionHandle {
  readonly taskId: string
  readonly backend = 'opfs' as const
  readonly transferOutput: TransferOutputSession
  readonly reopenedFrom?: ReceiveTaskRecord
  #record: ReceiveTaskRecord
  readonly #directory: FileSystemDirectoryHandle
  readonly #fileHandle: FileSystemFileHandle
  readonly #io: ObjectCheckpointCoordinator
  readonly #zip: ProgressiveZipWriter | undefined
  #singleFile: ReceiveFileRecord | undefined
  readonly #store: ReceiveStore
  readonly #lock: TaskLock
  readonly #windowPort: BrowserDownloadWindow
  readonly #diagnostics: OutputDiagnosticsPorts | undefined
  #closingIO: Promise<void> | undefined
  #outputTouched = false
  #rolledBack = false

  constructor(input: Readonly<{
    record: ReceiveTaskRecord
    reopenedFrom?: ReceiveTaskRecord
    directory: FileSystemDirectoryHandle
    fileHandle: FileSystemFileHandle
    io: ObjectCheckpointCoordinator
    zip: ProgressiveZipWriter | undefined
    singleFile: ReceiveFileRecord | undefined
    reopened: boolean
    store: ReceiveStore
    lock: TaskLock
    windowPort: BrowserDownloadWindow
    diagnostics?: OutputDiagnosticsPorts
  }>) {
    this.taskId = input.record.taskId
    if (input.reopenedFrom !== undefined) this.reopenedFrom = input.reopenedFrom
    this.#record = input.record
    this.#directory = input.directory
    this.#fileHandle = input.fileHandle
    this.#io = input.io
    this.#zip = input.zip
    this.#singleFile = input.singleFile
    this.#store = input.store
    this.#lock = input.lock
    this.#windowPort = input.windowPort
    this.#diagnostics = input.diagnostics
    this.transferOutput = Object.freeze({
      sessionId: input.record.taskId,
      hasUnfinishedCheckpoints: () => this.#zip?.hasUnfinishedCheckpoints() ??
        (this.#singleFile !== undefined && hasUnfinishedCheckpoints([this.#singleFile])),
      capabilities: Object.freeze({
        maxConcurrentFiles: OPFS_MAX_CONCURRENT_FILES,
        resumable: true,
        partialOutput: true,
        periodicCheckpoint: Object.freeze({
          intervalBytes: OPFS_CHECKPOINT_INTERVAL_BYTES,
          intervalMilliseconds: OPFS_CHECKPOINT_INTERVAL_MS,
        }),
      }),
      ...(input.zip === undefined || input.record.artifact.singleFileId !== undefined ? {} : {
        ensureDirectory: async (request: TransferDirectoryRequest) => {
          this.#outputTouched = true
          const zipPath = resolveZipEntryPath(input.record.artifact, request.path)
          if (zipPath === undefined) return
          await input.zip!.ensureDirectory(request.directoryId, zipPath, request.modifiedTimeMilliseconds)
        },
      }),
      ...(input.reopened ? {
        checkCompleted: (fileId: string, signal: AbortSignal) => this.#checkCompleted(fileId, signal),
      } : {}),
      openFile: (request: TransferFileRequest, signal: AbortSignal) => this.#openFile(request, signal),
    })
  }

  get record(): ReceiveTaskRecord {
    return this.#record
  }

  async settle(result: SettledTransferJobResult): Promise<ReceiveTaskRecord> {
    this.#outputTouched = true
    // A completed single-file commit is already durable, even if the transfer exits late.
    // Publication still verifies the physical size and only auto-saves on normal completion.
    if (this.#record.lifecycle.kind === 'ready-to-save') {
      await this.#closeIO()
      return this.#publishCompleted(this.#record.lifecycle.size, result)
    }
    if (this.#zip !== undefined && canSealZip(this.#zip, this.#record.artifact.singleFileId, result)) {
      return this.#settleCompletedZip(this.#zip, result)
    }

    const { files, truncatedLength } = await this.#closeIncompleteSession(result.status)
    if (this.#zip === undefined) {
      // A reopened task can reuse an existing completed row without another commit.
      const committed = files.find(file => file.status === 'completed')
      if (committed !== undefined) return this.#publishCompleted(committed.size, result)
    }
    if (result.status === 'completed') {
      return this.#settleIncomplete('failed', { ...result, error: new Error(MISSING_COMMITTED_FILE_MESSAGE) }, files)
    }
    return this.#settleIncomplete(result.status, result, files, truncatedLength)
  }

  async #settleCompletedZip(zip: ProgressiveZipWriter, result: SettledTransferJobResult): Promise<ReceiveTaskRecord> {
    // Preserve the exit status so a late pause or stop never triggers a browser download.
    if (result.status !== 'completed') {
      emitOutputTrace(this.#diagnostics?.trace, 'settlement', {
        backend: 'origin_private', task_id: this.taskId, job_status: result.status,
        transition: 'sealing_committed_single_file_zip',
      })
    }
    let size: bigint
    try {
      size = await zip.finalize()
    } catch (error) {
      await this.#closeIO()
      const pauseReason = storagePauseReason(error)
      if (pauseReason !== undefined) return this.#settleIncomplete('paused', { ...result, pauseReason, error })
      return this.#settleIncomplete('failed', { ...result, error })
    }
    await this.#closeIO()
    return this.#publishCompleted(size, result)
  }

  async #closeIncompleteSession(
    status: SettledTransferJobResult['status'],
  ): Promise<Readonly<{ files: readonly ReceiveFileRecord[]; truncatedLength?: bigint }>> {
    if (this.#zip === undefined || status === 'paused' || status === 'completed') {
      await this.#closeIO()
      return { files: await this.#store.listTaskFiles(this.taskId) }
    }
    try {
      const files = await this.#store.listTaskFiles(this.taskId)
      const trace = this.#diagnostics?.trace
      const tail = this.#io.failed ? undefined : planZipTailCleanup(this.#record, files, trace)
      const truncatedLength = tail && await truncateUnusedZipTail(this.#io, tail, trace)
      return truncatedLength === undefined ? { files } : { files, truncatedLength }
    } finally {
      await this.#closeIO()
    }
  }

  async rollbackUnactivated(): Promise<void> {
    if (this.#rolledBack || this.#outputTouched) return
    this.#rolledBack = true
    if (this.reopenedFrom !== undefined) {
      this.#record = await restoreReopenedTaskRecord(this.reopenedFrom, this.#store)
      emitOutputTrace(this.#diagnostics?.trace, 'reopen', {
        backend: 'origin_private', task_id: this.taskId, transition: 'rolled_back',
      })
      return
    }
    // Close the exclusive SyncAccessHandle before unlinking the freshly created object.
    await this.#closeIO()
    const removedPlaceholder = await removePrivateObject(
      this.#directory,
      (this.#record.target as OPFSTargetRecord).objectName,
    )
    await this.#store.deleteTask(this.taskId)
    emitOutputTrace(this.#diagnostics?.trace, 'output_reservation', {
      backend: 'origin_private', task_id: this.taskId, transition: 'rolled_back',
      removed_placeholder: removedPlaceholder,
    })
  }

  async close(): Promise<void> {
    await this.#closeIO()
    await this.#lock.release()
  }

  #publishCompleted(sealedSize: bigint, result: SettledTransferJobResult): Promise<ReceiveTaskRecord> {
    return publishCompletedOPFSTask({
      record: this.#record,
      fileHandle: this.#fileHandle,
      sealedSize,
      allocatedLength: this.#zip?.allocatedLength ?? sealedSize,
      result,
      store: this.#store,
      windowPort: this.#windowPort,
      ...(this.#diagnostics?.trace === undefined ? {} : { trace: this.#diagnostics.trace }),
      onRecordPersisted: record => { this.#record = record },
      onTruncated: physicalSize => this.#interruptTruncatedOutput(physicalSize, result),
    })
  }

  async #interruptTruncatedOutput(physicalSize: bigint, result: SettledTransferJobResult): Promise<ReceiveTaskRecord> {
    emitOutputTrace(this.#diagnostics?.trace, 'publication', {
      backend: 'origin_private', task_id: this.taskId, transition: 'incomplete', physical_bytes: String(physicalSize),
    })
    const files = await this.#store.listTaskFiles(this.taskId)
    const verified: ReceiveFileRecord[] = []
    for (const row of files) {
      const recovered = hasZipLayout(row) ? survivingZipCoverage(row, physicalSize) : survivingFileCoverage(row, physicalSize)
      if (recovered !== row) await this.#store.putFile(recovered)
      verified.push(recovered)
    }
    return this.#settleIncomplete('paused', { ...result, pauseReason: 'interrupted' }, verified)
  }

  async #settleIncomplete(
    status: IncompleteOPFSJobStatus,
    result: SettledTransferJobResult,
    knownFiles?: readonly ReceiveFileRecord[],
    truncatedLength?: bigint,
  ): Promise<ReceiveTaskRecord> {
    const files = knownFiles ?? await this.#store.listTaskFiles(this.taskId)
    const stored = summarizeStoredTaskFiles(files)

    const nextLifecycle = nextOPFSIncompleteLifecycle(this.#record.lifecycle, status, result, {
      isZip: this.#zip !== undefined,
      stored,
    })

    const currentTarget = this.#record.target as OPFSTargetRecord
    // Strip any prior `sealedSize` when settling incomplete (e.g. truncated output recovery).
    const target = {
      ...currentTarget,
      allocatedLength: truncatedLength ?? this.#zip?.allocatedLength ?? currentTarget.allocatedLength,
    }
    delete target.sealedSize
    const { sourceOmittedEntries: previousOmitted, ...baseRecord } = this.#record
    const sourceOmittedEntries = mergeSourceOmittedEntries(
      result.sourceOmittedEntries,
      previousOmitted,
      result.discoveryComplete,
    )
    const updated: ReceiveTaskRecord = Object.freeze({
      ...baseRecord,
      target: Object.freeze(target),
      lifecycle: nextLifecycle,
      ...(sourceOmittedEntries === undefined ? {} : { sourceOmittedEntries }),
      ...(result.sourceRevisionFailures === undefined
        ? {}
        : { sourceRevisionFailures: result.sourceRevisionFailures }),
      updatedAt: Date.now(),
    })
    if (result.interruptedOutput?.action === 'retire') await persistStoppedOPFS(this.#store, updated, files)
    else await this.#store.putTask(updated)
    this.#record = updated
    if (nextLifecycle.kind === 'failed' && stored.completedFiles === 0n) {
      await reclaimPrivateObject(this.#directory, target.objectName, this.taskId, this.#diagnostics?.trace)
    }
    emitOutputTrace(this.#diagnostics?.trace, 'settlement', {
      backend: 'origin_private',
      task_id: this.taskId,
      job_status: status,
      lifecycle: nextLifecycle.kind,
      ...(nextLifecycle.kind === 'paused' && {
        pause_reason: nextLifecycle.reason, retained_bytes: String(nextLifecycle.retainedBytes),
      }),
      completed_files: String(stored.completedFiles),
      failed_files: String(result.failedFiles + result.failedDirectories),
      ...(sourceOmittedEntries === undefined ? {} : { source_omitted_entries: String(sourceOmittedEntries) }),
    })
    return updated
  }

  async #checkCompleted(fileId: string, signal: AbortSignal): Promise<CompletedOutputFile | undefined> {
    signal.throwIfAborted()
    if (this.#zip !== undefined) {
      return this.#zip.completedFile(fileId)
    }
    const existing = this.#singleFile
    if (existing?.fileId !== fileId || existing.status !== 'completed') return undefined
    const physicalSize = await this.#io.size()
    return physicalSize === existing.size ? Object.freeze({ size: existing.size }) : undefined
  }

  async #openFile(request: TransferFileRequest, signal: AbortSignal): Promise<TransferOutputFile> {
    signal.throwIfAborted()
    this.#outputTouched = true
    if (this.#zip !== undefined) {
      return this.#openZipFile(request)
    }
    return this.#openSingleFile(request)
  }

  async #openZipFile(request: TransferFileRequest): Promise<TransferOutputFile> {
    const zip = this.#zip!
    const { singleFileId } = this.#record.artifact
    const zipPath = resolveZipFilePath(this.#record.artifact, request)
    if (singleFileId !== undefined && zip.completedFile(singleFileId) !== undefined) {
      throw new TypeError('Single-file ZIP is already committed')
    }
    const opened = await zip.openFile({
      fileId: request.fileId,
      path: zipPath,
      revision: request.revision,
      ...(request.sourceMetadata === undefined ? {} : { sourceMetadata: request.sourceMetadata }),
      exactSize: request.exactSize,
      ...(request.modifiedTimeMilliseconds === undefined
        ? {}
        : { modifiedTimeMilliseconds: request.modifiedTimeMilliseconds }),
    })
    return Object.freeze({
      completedRanges: opened.completedRanges,
      savedRevision: opened.record.revision,
      ...(opened.record.sourceMetadata === undefined
        ? {}
        : { savedSourceMetadata: opened.record.sourceMetadata }),
      savedSize: opened.record.size,
      writeAt: (offset: bigint, data: Uint8Array) => zip.writeFileSlice(opened, offset, data),
      checkpoint: (ranges: readonly ByteRange[]) => zip.checkpointFile(opened, ranges).then(() => 'saved' as const),
      commit: (ranges: readonly ByteRange[]) => singleFileId === undefined
        ? zip.commitFile(opened, ranges)
        : zip.commitSingleFile(opened, ranges, (member, size) => this.#persistSingleFile(member, size)),
      pause: (ranges: readonly ByteRange[]) => zip.checkpointFile(opened, ranges),
      abort: () => Promise.resolve(),
    })
  }

  async #persistSingleFile(row: ReceiveFileRecord, sealedSize: bigint): Promise<void> {
    // The checkpoint flushes the native object first. One IDB transaction makes both
    // the completed source and the offline export visible before the transfer detaches.
    const current = this.#record.target as OPFSTargetRecord
    const target = Object.freeze({
      ...current,
      allocatedLength: this.#zip?.allocatedLength ?? sealedSize,
      sealedSize,
    })
    const lifecycle = readyToSaveLifecycle(this.#record.lifecycle, sealedSize, target.fileName, undefined)
    const ready = completedOPFSTaskRecord(this.#record, target, lifecycle, this.#record.sourceOmittedEntries)
    await this.#store.putTaskAndFile(ready, row)
    if (this.#zip === undefined) this.#singleFile = row
    this.#record = ready
    emitOutputTrace(this.#diagnostics?.trace, 'publication', {
      backend: 'origin_private', task_id: this.taskId, artifact_kind: ready.artifact.kind,
      transition: 'ready_to_save', sealed_bytes: String(sealedSize),
    })
  }

  async #storeSingleFile(row: ReceiveFileRecord): Promise<void> {
    await this.#store.putFile(row)
    this.#singleFile = row
  }

  async #openSingleFile(request: TransferFileRequest): Promise<TransferOutputFile> {
    const existing = this.#singleFile
    const validExisting = existing?.fileId !== request.fileId ? undefined : survivingFileCoverage(existing, await this.#io.size())
    if (validExisting !== undefined && validExisting !== existing) await this.#storeSingleFile(validExisting)

    const buildFileRow = (status: 'receiving' | 'completed', ranges: readonly ByteRange[]): ReceiveFileRecord =>
      Object.freeze({
        id: fileRecordId(this.taskId, request.fileId),
        taskId: this.taskId,
        fileId: request.fileId,
        revision: request.revision,
        ...(request.sourceMetadata === undefined ? {} : { sourceMetadata: request.sourceMetadata }),
        path: request.path,
        size: request.exactSize,
        completedRanges: toRangeTuples(ranges),
        status,
      })

    const persistReceiving = (ranges: readonly ByteRange[]) => {
      const row = buildFileRow('receiving', ranges)
      // Coordinator flushes the SyncAccessHandle BEFORE writing `completedRanges` to IDB.
      return this.#io.checkpoint('opfs-file-receiving', () => this.#storeSingleFile(row))
    }

    return Object.freeze({
      completedRanges: validExisting === undefined ? Object.freeze([]) : fromRangeTuples(validExisting.completedRanges),
      ...(validExisting === undefined ? {} : {
        savedRevision: validExisting.revision,
        ...(validExisting.sourceMetadata === undefined ? {} : { savedSourceMetadata: validExisting.sourceMetadata }),
        savedSize: validExisting.size,
      }),
      writeAt: (offset: bigint, data: Uint8Array) => this.#io.writeAt(offset, data),
      checkpoint: (ranges: readonly ByteRange[]) => persistReceiving(ranges).then(() => 'saved' as const),
      commit: async (ranges: readonly ByteRange[]) => {
        await this.#io.truncate(request.exactSize)
        const row = buildFileRow('completed', ranges)
        await this.#io.checkpoint('opfs-file-completed', () => this.#persistSingleFile(row, request.exactSize))
      },
      pause: (ranges: readonly ByteRange[]) => persistReceiving(ranges),
      abort: () => Promise.resolve(),
    })
  }

  #closeIO(): Promise<void> {
    this.#closingIO ??= this.#io.close().catch(() => undefined)
    return this.#closingIO
  }
}
