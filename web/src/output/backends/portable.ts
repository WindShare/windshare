import { bigintToSafeNumber } from '../../content/geometry'
import { transferFailureReason, classifyNativeError, isPortableLimitExceededError, portableLimitExceededError } from '../../transfer/fault'
import type { SettledTransferJobResult } from '../../transfer/job'
import type {
  TransferDirectoryRequest,
  TransferFileRequest,
  TransferOutputFile,
  TransferOutputSession,
} from '../../transfer/output-port'
import { transitionReceiveState, type ReceiveFailureReason } from '../../transfer/state'
import { emitOutputTrace, type OutputDiagnosticsPorts, type OutputTraceSource } from '../diagnostics'
import type { ReceiveOperationDisplay } from '../model/operation-display'
import type { ReceiveStore } from '../store/database'
import type { ReceiveTaskRecord } from '../store/types'
import { StreamingZipWriter } from '../zip/streaming-zip'
import {
  artifactDownloadMediaType,
  triggerBrowserDownload,
  type BrowserDownloadWindow,
} from './browser-handoff'
import {
  MISSING_COMMITTED_FILE_MESSAGE,
  PORTABLE_MAX_BYTES,
  mergeSourceOmittedEntries,
  resolveZipEntryPath,
  resolveZipFilePath,
  type OutputSessionHandle,
  type StartBackendTaskInput,
} from './contract'

const BROWSER_DOWNLOADS_DESTINATION = Object.freeze({ kind: 'browser-downloads' as const })

export interface OpenPortableSessionInput {
  readonly task: StartBackendTaskInput
  readonly windowPort: BrowserDownloadWindow
  readonly store?: ReceiveStore
  readonly maxBytes?: bigint
  readonly diagnostics?: OutputDiagnosticsPorts
}

/**
 * Builds the terminal portable handoff record shared by completed transfers and
 * preview-blob fast-path saves so browser history behaves identically regardless of timing.
 */
export function createCompletedPortableRecord(input: Readonly<{
  task: StartBackendTaskInput
  now?: number
}>): ReceiveTaskRecord {
  const now = input.now ?? Date.now()
  const started = transitionReceiveState(input.task.lifecycle, {
    kind: 'download-started',
    retained: false,
    fileName: input.task.artifact.name,
  }, now)
  const display = portableDisplay(input.task.display, input.task.artifact.name, now)
  return Object.freeze({
    taskId: input.task.taskId,
    shareInstance: input.task.selection.shareInstance,
    selectionKey: input.task.selectionKey,
    selection: input.task.selection,
    artifact: input.task.artifact,
    backend: 'portable',
    lifecycle: started,
    target: Object.freeze({ kind: 'portable', fileName: input.task.artifact.name }),
    ...(display === undefined ? {} : { display }),
    updatedAt: now,
  })
}

export function handoffLocalPortableBlob(input: Readonly<{
  task: StartBackendTaskInput
  blob: Blob
  windowPort: BrowserDownloadWindow
  trace?: OutputTraceSource
  now?: number
}>): ReceiveTaskRecord {
  const mediaType = artifactDownloadMediaType(input.task.artifact.kind)
  triggerBrowserDownload(input.windowPort, input.blob, input.task.artifact.name, mediaType)
  emitOutputTrace(input.trace, 'publication', {
    backend: 'portable',
    task_id: input.task.taskId,
    transition: 'committed',
  })
  return createCompletedPortableRecord({
    task: input.task,
    ...(input.now === undefined ? {} : { now: input.now }),
  })
}

export async function persistPortableHistory(
  store: ReceiveStore | undefined,
  record: ReceiveTaskRecord,
  trace?: OutputTraceSource,
): Promise<void> {
  if (store === undefined) return
  await store.putTask(record).catch((error: unknown) => {
    emitOutputTrace(trace, 'publication', {
      backend: 'portable',
      task_id: record.taskId,
      transition: 'history_persist_failed',
      error_class: classifyNativeError(error),
    })
  })
}

/**
 * In-memory Blob / streaming ZIP backend for small files and fallback environments
 * where FSA and OPFS are unavailable. Hands the finished result directly to the browser.
 */
export function openPortableSession(input: OpenPortableSessionInput): OutputSessionHandle {
  const maxBytes = input.maxBytes ?? PORTABLE_MAX_BYTES
  const downloading = transitionReceiveState(input.task.lifecycle, { kind: 'downloading' })
  const display = portableDisplay(input.task.display)

  const baseRecord: ReceiveTaskRecord = Object.freeze({
    taskId: input.task.taskId,
    shareInstance: input.task.selection.shareInstance,
    selectionKey: input.task.selectionKey,
    selection: input.task.selection,
    artifact: input.task.artifact,
    backend: 'portable',
    lifecycle: downloading,
    target: Object.freeze({ kind: 'portable', fileName: input.task.artifact.name }),
    ...(display === undefined ? {} : { display }),
    updatedAt: Date.now(),
  })

  return new PortableSessionHandle(baseRecord, maxBytes, input.windowPort, input.store, input.diagnostics)
}

type PortableArtifact =
  | { readonly kind: 'original-file'; committed: Uint8Array<ArrayBuffer> | undefined }
  | { readonly kind: 'zip-archive'; readonly writer: StreamingZipWriter; members: 'tree' | 'single-pending' | 'single-committed' }

function finishPortableArtifact(artifact: PortableArtifact, mediaType: string): Blob | undefined {
  if (artifact.kind === 'zip-archive') {
    // Empty trees are valid archives, but packaging a single file must never hide a missing source.
    return artifact.members === 'single-pending' ? undefined : artifact.writer.finalize()
  }
  const bytes = artifact.committed
  artifact.committed = undefined
  return bytes === undefined ? undefined : new Blob([bytes], { type: mediaType })
}

class PortableSessionHandle implements OutputSessionHandle {
  readonly taskId: string
  readonly backend = 'portable' as const
  readonly transferOutput: TransferOutputSession
  readonly #baseRecord: ReceiveTaskRecord
  readonly #maxBytes: bigint
  readonly #windowPort: BrowserDownloadWindow
  readonly #store: ReceiveStore | undefined
  readonly #diagnostics: OutputDiagnosticsPorts | undefined
  readonly #artifact: PortableArtifact
  #settled = false

  constructor(
    baseRecord: ReceiveTaskRecord,
    maxBytes: bigint,
    windowPort: BrowserDownloadWindow,
    store?: ReceiveStore,
    diagnostics?: OutputDiagnosticsPorts,
  ) {
    this.taskId = baseRecord.taskId
    this.#baseRecord = baseRecord
    this.#maxBytes = maxBytes
    this.#windowPort = windowPort
    this.#store = store
    this.#diagnostics = diagnostics
    this.#artifact = baseRecord.artifact.kind === 'zip-archive'
      ? {
          kind: 'zip-archive',
          writer: new StreamingZipWriter({ maxBytes }),
          members: baseRecord.artifact.singleFileId === undefined ? 'tree' : 'single-pending',
        }
      : { kind: 'original-file', committed: undefined }
    this.transferOutput = Object.freeze({
      sessionId: baseRecord.taskId,
      capabilities: Object.freeze({
        // Sequential streaming ZIP writes one member at a time to avoid extra buffering.
        maxConcurrentFiles: 1,
        resumable: false,
        partialOutput: false,
      }),
      ...(this.#artifact.kind === 'zip-archive' && this.#artifact.members === 'tree' ? {
        ensureDirectory: (req: TransferDirectoryRequest, signal: AbortSignal) => this.#ensureDir(req, signal),
      } : {}),
      openFile: (request: TransferFileRequest, signal: AbortSignal) => this.#openFile(request, signal),
    })
  }

  get record(): ReceiveTaskRecord {
    return this.#baseRecord
  }

  async settle(result: SettledTransferJobResult): Promise<ReceiveTaskRecord> {
    this.#settled = true
    const sourceOmittedEntries = mergeSourceOmittedEntries(
      result.sourceOmittedEntries,
      undefined,
      result.discoveryComplete,
    )
    if (result.status !== 'completed') {
      return this.#settleFailed(result, sourceOmittedEntries, false)
    }
    const mediaType = artifactDownloadMediaType(this.#baseRecord.artifact.kind)
    const blob = finishPortableArtifact(this.#artifact, mediaType)
    if (blob === undefined) {
      return this.#settleFailed(
        { ...result, status: 'failed', error: result.error ?? new Error(MISSING_COMMITTED_FILE_MESSAGE) },
        sourceOmittedEntries,
        true,
      )
    }

    triggerBrowserDownload(this.#windowPort, blob, this.#baseRecord.artifact.name, mediaType)
    emitOutputTrace(this.#diagnostics?.trace, 'publication', {
      backend: 'portable',
      task_id: this.taskId,
      artifact_kind: this.#baseRecord.artifact.kind,
      transition: 'committed',
      ...(sourceOmittedEntries === undefined ? {} : { source_omitted_entries: String(sourceOmittedEntries) }),
    })

    const started = transitionReceiveState(this.#baseRecord.lifecycle, {
      kind: 'download-started',
      retained: false,
      fileName: this.#baseRecord.artifact.name,
      contentWarning: result.contentWarning ?? null,
    })
    const record: ReceiveTaskRecord = Object.freeze({
      ...this.#baseRecord,
      lifecycle: started,
      ...(sourceOmittedEntries === undefined ? {} : { sourceOmittedEntries }),
      updatedAt: Date.now(),
    })
    await this.#persistHistory(record)
    return record
  }

  async #settleFailed(
    result: SettledTransferJobResult,
    sourceOmittedEntries: bigint | undefined,
    missingCommittedFile: boolean,
  ): Promise<ReceiveTaskRecord> {
    this.#discardArtifact()
    const reason = failedReasonFor(result)
    const isStopped = result.status === 'stopped' || (result.status === 'partial' && result.partialReason === 'stopped')
    const warning = isStopped ? null : (result.contentWarning ?? null)
    const failed = transitionReceiveState(this.#baseRecord.lifecycle, {
      kind: 'failed',
      reason,
      ...(reason === 'error' && result.error instanceof Error ? { detail: result.error.message } : {}),
      contentWarning: warning,
    })
    emitOutputTrace(this.#diagnostics?.trace, 'settlement', {
      backend: 'portable',
      task_id: this.taskId,
      transition: 'failed',
      reason,
      ...(missingCommittedFile ? { missing_committed_file: true } : {}),
    })
    const record: ReceiveTaskRecord = Object.freeze({
      ...this.#baseRecord,
      lifecycle: failed,
      ...(sourceOmittedEntries === undefined ? {} : { sourceOmittedEntries }),
      ...(result.sourceRevisionFailures === undefined
        ? {}
        : { sourceRevisionFailures: result.sourceRevisionFailures }),
      updatedAt: Date.now(),
    })
    await this.#persistHistory(record)
    return record
  }

  async rollbackUnactivated(): Promise<void> {
    // Portable sessions defer persistence until settlement, so nothing was written on open.
  }

  async close(): Promise<void> {
    if (!this.#settled) this.#discardArtifact()
  }

  #discardArtifact(): void {
    if (this.#artifact.kind === 'zip-archive') this.#artifact.writer.abort()
    else this.#artifact.committed = undefined
  }

  async #ensureDir(request: TransferDirectoryRequest, signal: AbortSignal): Promise<void> {
    signal.throwIfAborted()
    const zipPath = resolveZipEntryPath(this.#baseRecord.artifact, request.path)
    if (zipPath === undefined || this.#artifact.kind !== 'zip-archive') return
    this.#artifact.writer.addDirectory(zipPath, request.modifiedTimeMilliseconds)
  }

  async #openFile(request: TransferFileRequest, signal: AbortSignal): Promise<TransferOutputFile> {
    signal.throwIfAborted()
    if (request.exactSize > this.#maxBytes) {
      throw portableLimitExceededError(this.#maxBytes)
    }

    const artifact = this.#artifact
    if (artifact.kind === 'zip-archive') {
      const zipPath = resolveZipFilePath(this.#baseRecord.artifact, request)
      if (artifact.members === 'single-committed') throw new TypeError('Single-file ZIP is already committed')
      const zipFile = artifact.writer.beginFile(zipPath, request.exactSize, request.modifiedTimeMilliseconds)
      let expectedOffset = 0n
      const outOfOrder = new Map<bigint, Uint8Array>()
      const discard = async () => {
        outOfOrder.clear()
        zipFile.abort()
      }
      return Object.freeze({
        completedRanges: Object.freeze([]),
        writeAt: async (offset: bigint, data: Uint8Array) => {
          if (offset === expectedOffset) {
            zipFile.write(data)
            expectedOffset += BigInt(data.byteLength)
            while (outOfOrder.has(expectedOffset)) {
              const next = outOfOrder.get(expectedOffset)!
              outOfOrder.delete(expectedOffset)
              zipFile.write(next)
              expectedOffset += BigInt(next.byteLength)
            }
          } else {
            outOfOrder.set(offset, data.slice())
          }
        },
        checkpoint: () => Promise.resolve('skipped' as const),
        commit: async () => {
          zipFile.close()
          if (artifact.members === 'single-pending') artifact.members = 'single-committed'
        },
        pause: discard,
        abort: discard,
      })
    }

    const sizeNumber = bigintToSafeNumber(request.exactSize, 'portable file size')
    const buffer = new Uint8Array(sizeNumber)
    artifact.committed = undefined
    return Object.freeze({
      completedRanges: Object.freeze([]),
      writeAt: async (offset: bigint, data: Uint8Array) => {
        const start = bigintToSafeNumber(offset, 'portable write offset')
        if (offset + BigInt(data.byteLength) > request.exactSize) {
          throw new RangeError('Portable write exceeds declared file size')
        }
        buffer.set(data, start)
      },
      checkpoint: () => Promise.resolve('skipped' as const),
      commit: async () => { artifact.committed = buffer },
      pause: () => Promise.resolve(),
      abort: async () => { artifact.committed = undefined },
    })
  }

  async #persistHistory(record: ReceiveTaskRecord): Promise<void> {
    await persistPortableHistory(this.#store, record, this.#diagnostics?.trace)
  }
}

function portableDisplay(
  display: ReceiveOperationDisplay | undefined,
  fallbackLabel?: string,
  now = Date.now(),
): ReceiveOperationDisplay | undefined {
  if (display !== undefined) {
    return Object.freeze({ ...display, destinationLabel: BROWSER_DOWNLOADS_DESTINATION })
  }
  if (fallbackLabel === undefined) return undefined
  return Object.freeze({
    objectLabel: fallbackLabel,
    destinationLabel: BROWSER_DOWNLOADS_DESTINATION,
    createdAtMilliseconds: now,
  })
}

function failedReasonFor(result: SettledTransferJobResult): ReceiveFailureReason {
  if (isPortableLimitExceededError(result.error)) return 'portable-limit-exceeded'
  const reason = transferFailureReason(result.error)
  if (reason !== 'error') return reason
  if (result.status === 'source-changed') return 'source-changed'
  if (result.status === 'source-busy') return 'source-busy'
  if (result.status === 'stopped' || (result.status === 'partial' && result.partialReason === 'stopped')) return 'cancelled'
  return 'error'
}
