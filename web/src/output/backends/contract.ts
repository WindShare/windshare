import type { ArtifactChoice, ArtifactOffers, OfferResumeSupport, SaveBackendKind } from '../model/offers'
import type { ReceiveOperationDisplay } from '../model/operation-display'
import { NATIVE_SUPPORT_PROBE_TIMEOUT_MS, probeNativeObjectSupport, type NativeSupportRuntime } from '../native-object/support'
import type { SelectionShape } from '../../transfer/discovery'
import type { TransferOutputSession } from '../../transfer/output-port'
import type { ResolvedArtifactSpec, SelectionSpec } from '../../transfer/selection'
import { transitionReceiveState, type ReceiveLifecycleState, type SafeRenamedSummary } from '../../transfer/state'
import type { SettledTransferJobResult } from '../../transfer/job'
import type { ReceiveStore } from '../store/database'
import { summarizeStoredTaskFiles, type ReceiveTaskRecord, type TaskTargetRecord } from '../store/types'
import { supportsBrowserDownload, type BrowserDownloadWindow } from './browser-handoff'

const MEBIBYTE = 1024n * 1024n

/** Small complete single files prefer an instant browser download without picker/OPFS ceremony. */
export const SMALL_FILE_PORTABLE_THRESHOLD_BYTES = 16n * MEBIBYTE
/** Portable in-memory Blob assembly is capped to protect browser tab memory. */
export const PORTABLE_MAX_BYTES = 64n * MEBIBYTE
/** Shared diagnostic detail when single-file settlement sees `completed` without any committed file. */
export const MISSING_COMMITTED_FILE_MESSAGE = 'Missing committed browser file'

export interface BrowserOutputWindow extends BrowserDownloadWindow, NativeSupportRuntime {
  readonly indexedDB?: IDBFactory
  readonly navigator?: {
    readonly locks?: LockManager
    readonly storage?: StorageManager
  }
  readonly showDirectoryPicker?: (options?: { mode?: 'read' | 'readwrite' }) => Promise<FileSystemDirectoryHandle>
}

export interface BrowserOutputCapabilities {
  readonly indexedDb: boolean
  readonly fsa: boolean
  readonly opfs: boolean
  readonly portable: boolean
  readonly availableStorageBytes: bigint | null
}

export interface OutputSessionHandle {
  readonly taskId: string
  readonly backend: SaveBackendKind
  readonly transferOutput: TransferOutputSession
  /** Authoritative persisted task record currently owned by this open session. */
  readonly record?: ReceiveTaskRecord
  /** Authoritative record read under the task lock immediately before reopening transitioned it to `downloading`. */
  readonly reopenedFrom?: ReceiveTaskRecord
  /** Optional live subscription for incremental safe-name adjustments during an active session. */
  subscribeSafeRenamed?(listener: (summary: SafeRenamedSummary) => void): () => void
  /** Settles the backend after `TransferJob.run()` finishes and persists the final task record. */
  settle(result: SettledTransferJobResult): Promise<ReceiveTaskRecord>
  /**
   * Undoes durable reservation or reopen state mutations when startup aborts before
   * `TransferJob` activation. Must be invoked while the session still holds its task lock;
   * becomes a no-op once output writes or settlement begin.
   */
  rollbackUnactivated(): Promise<void>
  /** Closes live handles and releases the cross-tab Web Lock without deleting retained data. */
  close(): Promise<void>
}

export interface PreparedFSAPicker {
  readonly picked: Promise<FileSystemDirectoryHandle>
}

/** Restricted browser contexts (e.g. private iframes) throw SecurityError on the `indexedDB` getter itself. */
export function safeIndexedDB(windowPort: BrowserOutputWindow): IDBFactory | undefined {
  try {
    return windowPort.indexedDB
  } catch {
    return undefined
  }
}

export async function probeBrowserOutputCapabilities(
  windowPort: BrowserOutputWindow,
  signal?: AbortSignal,
): Promise<BrowserOutputCapabilities> {
  signal?.throwIfAborted()
  const indexedDb = typeof safeIndexedDB(windowPort)?.open === 'function'
  const portable = supportsBrowserDownload(windowPort)
  const fsa = indexedDb && typeof windowPort.showDirectoryPicker === 'function'
  const storage = windowPort.navigator?.storage
  const hasOpfsDir = typeof storage?.getDirectory === 'function'
  const opfs = hasOpfsDir && indexedDb && portable
    ? await probeOpfsSupport(windowPort, storage, signal)
    : false
  signal?.throwIfAborted()
  const availableStorageBytes = opfs ? await estimateAvailableBytes(storage) : null
  signal?.throwIfAborted()
  return Object.freeze({ indexedDb, fsa, opfs, portable, availableStorageBytes })
}

async function probeOpfsSupport(
  windowPort: BrowserOutputWindow,
  storage: StorageManager,
  signal?: AbortSignal,
): Promise<boolean> {
  signal?.throwIfAborted()
  if (windowPort.Worker === undefined) return false
  // WebKit ephemeral contexts and Safari Private Browsing expose both
  // `navigator.storage.getDirectory` and worker `createSyncAccessHandle`, yet
  // reject `getDirectory()` at runtime (`UnknownError` / `SecurityError`).
  // Probe both in parallel so worker creation stays synchronous, latency stays
  // single-round-trip, and either failure cancels the peer probe immediately.
  const workerAbort = new AbortController()
  const rootAbort = new AbortController()
  const onParentAbort = () => {
    const reason = opfsProbeAbortReason(signal)
    workerAbort.abort(reason)
    rootAbort.abort(reason)
  }
  signal?.addEventListener('abort', onParentAbort, { once: true })
  try {
    const workerProbe = probeNativeObjectSupport(windowPort, workerAbort.signal).then(
      supported => {
        if (!supported && !signal?.aborted) rootAbort.abort()
        return supported
      },
      () => {
        if (signal?.aborted) throw opfsProbeAbortReason(signal)
        rootAbort.abort()
        return false
      },
    )
    const rootProbe = probeOriginPrivateDirectory(storage, rootAbort.signal).then(
      accessible => {
        if (!accessible && !signal?.aborted) workerAbort.abort()
        return accessible
      },
      () => {
        if (signal?.aborted) throw opfsProbeAbortReason(signal)
        workerAbort.abort()
        return false
      },
    )
    const [nativeWorker, rootAccessible] = await Promise.all([workerProbe, rootProbe])
    signal?.throwIfAborted()
    return nativeWorker && rootAccessible
  } finally {
    signal?.removeEventListener('abort', onParentAbort)
  }
}

function probeOriginPrivateDirectory(
  storage: StorageManager,
  signal?: AbortSignal,
): Promise<boolean> {
  if (signal?.aborted) return Promise.reject(opfsProbeAbortReason(signal))
  let request: Promise<FileSystemDirectoryHandle>
  try {
    request = Promise.resolve(storage.getDirectory())
  } catch {
    return Promise.resolve(false)
  }
  return new Promise((resolve, reject) => {
    let settled = false
    const cleanup = () => {
      clearTimeout(timer)
      signal?.removeEventListener('abort', onAbort)
    }
    const onAbort = () => {
      if (settled) return
      settled = true
      cleanup()
      reject(opfsProbeAbortReason(signal))
    }
    const finish = (accessible: boolean) => {
      if (settled) return
      settled = true
      cleanup()
      resolve(accessible)
    }
    const timer = setTimeout(() => finish(false), NATIVE_SUPPORT_PROBE_TIMEOUT_MS)
    signal?.addEventListener('abort', onAbort, { once: true })
    void request.then(
      handle => finish(isOriginPrivateDirectoryHandle(handle)),
      () => finish(false),
    )
  })
}

function isOriginPrivateDirectoryHandle(handle: unknown): handle is FileSystemDirectoryHandle {
  try {
    return typeof handle === 'object' &&
      handle !== null &&
      typeof (handle as Partial<FileSystemDirectoryHandle>).getDirectoryHandle === 'function'
  } catch {
    return false
  }
}

function opfsProbeAbortReason(signal: AbortSignal | undefined): unknown {
  return signal?.reason ?? new DOMException('OPFS capability probe aborted', 'AbortError')
}

export function estimateAvailableStorageBytes(windowPort: BrowserOutputWindow): Promise<bigint | null> {
  return estimateAvailableBytes(windowPort.navigator?.storage)
}

export function planArtifactOffers(input: Readonly<{
  epoch: bigint
  selectionKey: string
  shape: SelectionShape
  capabilities: BrowserOutputCapabilities
}>): ArtifactOffers {
  const { epoch, selectionKey, shape, capabilities } = input
  if (shape.kind === 'empty') {
    return Object.freeze({ kind: 'selection-empty', epoch, selectionKey })
  }
  if (shape.kind === 'single-file') {
    return planSingleFileOffers(epoch, selectionKey, shape, capabilities)
  }
  return planTreeOffers(epoch, selectionKey, shape, capabilities)
}

function planSingleFileOffers(
  epoch: bigint,
  selectionKey: string,
  shape: Extract<SelectionShape, { kind: 'single-file' }>,
  caps: BrowserOutputCapabilities,
): ArtifactOffers {
  const rootPath = Object.freeze(shape.sourcePath.slice(0, -1))
  const artifact: ResolvedArtifactSpec = Object.freeze({
    kind: 'original-file',
    name: shape.file.name,
    rootPath,
    singleFileId: shape.file.idText,
    singleFilePath: shape.sourcePath,
    singleFileSize: shape.exactBytes,
  })
  const fsaArtifact: ResolvedArtifactSpec = Object.freeze({
    kind: 'directory-tree',
    name: shape.file.name,
    rootPath,
    singleFileId: shape.file.idText,
    singleFilePath: shape.sourcePath,
    singleFileSize: shape.exactBytes,
  })

  const choices: ArtifactChoice[] = []
  const fitsPortable = caps.portable && shape.exactBytes <= PORTABLE_MAX_BYTES
  const fitsOpfs = caps.opfs && (caps.availableStorageBytes === null || shape.exactBytes <= caps.availableStorageBytes)
  const preferPortable = fitsPortable && shape.exactBytes <= SMALL_FILE_PORTABLE_THRESHOLD_BYTES

  const primaryCandidates: readonly ('portable' | 'opfs')[] = preferPortable
    ? ['portable', 'opfs']
    : ['opfs', 'portable']
  for (const backend of primaryCandidates) {
    if (backend === 'portable' && fitsPortable) {
      choices.push(makeChoice('portable:file', 'portable', artifact, choices.length === 0, shape.exactBytes))
    } else if (backend === 'opfs' && fitsOpfs) {
      choices.push(makeChoice('opfs:file', 'opfs', artifact, choices.length === 0, shape.exactBytes))
    }
  }
  if (caps.fsa) {
    choices.push(makeChoice('fsa:file', 'fsa', fsaArtifact, choices.length === 0, shape.exactBytes))
  }

  if (choices.length === 0) {
    return Object.freeze({
      kind: 'unavailable',
      epoch,
      selectionKey,
      reason: unavailableOfferReason(caps, fitsOpfs, shape.exactBytes),
    })
  }

  return Object.freeze({
    kind: 'ready',
    epoch,
    selectionKey,
    primary: choices[0]!,
    alternatives: Object.freeze(choices.slice(1)),
    zip: null,
  })
}

function planTreeOffers(
  epoch: bigint,
  selectionKey: string,
  shape: Extract<SelectionShape, { kind: 'tree' }>,
  caps: BrowserOutputCapabilities,
): ArtifactOffers {
  const folderArtifact: ResolvedArtifactSpec = Object.freeze({
    kind: 'directory-tree',
    name: shape.suggestedName,
    rootPath: shape.rootPath,
  })
  const zipName = shape.suggestedName.toLowerCase().endsWith('.zip')
    ? shape.suggestedName
    : `${shape.suggestedName}.zip`
  const zipArtifact: ResolvedArtifactSpec = Object.freeze({
    kind: 'zip-archive',
    name: zipName,
    rootPath: shape.rootPath,
  })

  const choices: ArtifactChoice[] = []
  if (caps.fsa) {
    choices.push(makeChoice('fsa:tree', 'fsa', folderArtifact, true, shape.knownBytes))
  }

  const fitsOpfs = caps.opfs && (caps.availableStorageBytes === null || shape.knownBytes <= caps.availableStorageBytes)
  const zip = selectTreeZipChoice(shape, caps, fitsOpfs, zipArtifact, choices.length === 0)
  if (zip !== null) choices.push(zip)
  if (shouldOfferQuickPortableZip(shape, caps, zip)) {
    choices.push(makeChoice('portable:zip', 'portable', zipArtifact, false, shape.knownBytes))
  }

  if (choices.length === 0) {
    return Object.freeze({
      kind: 'unavailable',
      epoch,
      selectionKey,
      reason: unavailableOfferReason(caps, fitsOpfs, shape.knownBytes),
    })
  }

  return Object.freeze({
    kind: 'ready',
    epoch,
    selectionKey,
    primary: choices[0]!,
    alternatives: Object.freeze(choices.slice(1)),
    zip,
  })
}

function selectTreeZipChoice(
  shape: Extract<SelectionShape, { kind: 'tree' }>,
  caps: BrowserOutputCapabilities,
  fitsOpfs: boolean,
  zipArtifact: ResolvedArtifactSpec,
  recommended: boolean,
): ArtifactChoice | null {
  if (fitsOpfs) {
    return makeChoice('opfs:zip', 'opfs', zipArtifact, recommended, shape.knownBytes)
  }
  // knownBytes is a monotonic lower bound, so reject portable ZIP as soon as it exceeds the cap.
  if (caps.portable && shape.knownBytes <= PORTABLE_MAX_BYTES) {
    return makeChoice('portable:zip', 'portable', zipArtifact, recommended, shape.knownBytes)
  }
  return null
}

function shouldOfferQuickPortableZip(
  shape: Extract<SelectionShape, { kind: 'tree' }>,
  caps: BrowserOutputCapabilities,
  zip: ArtifactChoice | null,
): boolean {
  return caps.opfs && caps.portable && zip?.backend === 'opfs' &&
    shape.complete && shape.knownBytes <= SMALL_FILE_PORTABLE_THRESHOLD_BYTES
}

function unavailableOfferReason(
  caps: BrowserOutputCapabilities,
  fitsOpfs: boolean,
  bytes: bigint,
): 'storage-full' | 'portable-limit-exceeded' | 'no-safe-destination' {
  if (caps.opfs && !fitsOpfs) return 'storage-full'
  if (caps.portable && bytes > PORTABLE_MAX_BYTES) return 'portable-limit-exceeded'
  return 'no-safe-destination'
}

function resumeSupportForBackend(backend: SaveBackendKind): OfferResumeSupport {
  if (backend === 'opfs') return 'continuous'
  return backend === 'fsa' ? 'pause' : 'none'
}

function makeChoice(
  choiceId: string,
  backend: SaveBackendKind,
  artifact: ResolvedArtifactSpec,
  recommended: boolean,
  estimatedBytes: bigint,
): ArtifactChoice {
  return Object.freeze({
    choiceId,
    backend,
    artifactKind: artifact.kind,
    artifact,
    resumeSupport: resumeSupportForBackend(backend),
    recommended,
    suggestedName: artifact.name,
    estimatedBytes,
  })
}

async function estimateAvailableBytes(storage: StorageManager | undefined): Promise<bigint | null> {
  if (typeof storage?.estimate !== 'function') return null
  try {
    const estimate = await storage.estimate()
    if (typeof estimate.quota !== 'number' || !Number.isFinite(estimate.quota)) return null
    const usage = typeof estimate.usage === 'number' && Number.isFinite(estimate.usage) ? estimate.usage : 0
    return BigInt(Math.max(0, Math.floor(estimate.quota - usage)))
  } catch {
    return null
  }
}

export interface StartBackendTaskInput {
  readonly taskId: string
  readonly selection: SelectionSpec
  readonly selectionKey: string
  readonly artifact: ResolvedArtifactSpec
  readonly lifecycle: ReceiveLifecycleState
  readonly display?: ReceiveOperationDisplay
  readonly safeRenamed?: SafeRenamedSummary
}

/**
 * Maps a result-root-relative path to its path inside a ZIP archive.
 * When anchored at a single source directory, entries stay nested under that
 * directory name so extracting the archive mirrors the direct-folder layout.
 */
export function resolveZipEntryPath(
  artifact: ResolvedArtifactSpec,
  relativePath: readonly string[],
): readonly string[] | undefined {
  const archiveRoot = artifact.rootPath?.at(-1)
  if (archiveRoot === undefined) {
    return relativePath.length > 0 ? relativePath : undefined
  }
  return Object.freeze([archiveRoot, ...relativePath])
}

/**
 * Reconciles omitted source-entry counts across resumable runs.
 * Complete discovery traverses the whole selected tree from scratch so its count is
 * authoritative; incomplete runs retain the larger bound observed so far.
 */
export function mergeSourceOmittedEntries(
  observed: bigint | undefined,
  previous: bigint | undefined,
  discoveryComplete: boolean,
): bigint | undefined {
  const current = observed !== undefined && observed > 0n ? observed : 0n
  const prior = previous !== undefined && previous > 0n ? previous : 0n
  const maxObserved = current > prior ? current : prior
  const total = discoveryComplete ? current : maxObserved
  return total > 0n ? total : undefined
}

export function beginDownloadAttempt<Target extends TaskTargetRecord>(
  task: Omit<ReceiveTaskRecord, 'target' | 'updatedAt'> & { readonly target: Target },
  now = Date.now(),
): ReceiveTaskRecord & { readonly target: Target } {
  // A tab can close before settlement. Persist only this attempt's warnings and
  // replacement candidates, keeping the original record intact for startup rollback.
  const next = {
    ...task,
    lifecycle: transitionReceiveState(task.lifecycle, { kind: 'downloading', contentWarning: null }, now),
    updatedAt: now,
  }
  delete next.sourceRevisionFailures
  return Object.freeze(next)
}

/**
 * Persisted lifecycle states eligible to reopen once the caller holds the task Web Lock.
 * Includes `downloading` and `preparing` because a crashed tab releases its Web Lock
 * before inventory normalization converts the abandoned row to `paused (interrupted)`.
 */
export function canReopenPersistedState(state: ReceiveLifecycleState): boolean {
  return state.kind === 'paused' || state.kind === 'downloading' || state.kind === 'preparing'
}

/**
 * Reloads the authoritative persisted task row after acquiring its exclusive task lock,
 * preventing a stale pre-lock snapshot from resurrecting a deleted task or reopening one
 * that already settled in another tab.
 */
export async function loadLockedReopenableTask<Kind extends 'opfs' | 'fsa'>(
  store: Pick<ReceiveStore, 'getTask'>,
  taskId: string,
  expectedTargetKind: Kind,
  signal?: AbortSignal,
): Promise<ReceiveTaskRecord & { readonly target: Extract<TaskTargetRecord, { readonly kind: Kind }> }> {
  signal?.throwIfAborted()
  const current = await store.getTask(taskId)
  signal?.throwIfAborted()
  if (current === undefined) {
    throw new DOMException('This download record no longer exists', 'NotFoundError')
  }
  if (current.target.kind !== expectedTargetKind) {
    const label = expectedTargetKind === 'opfs' ? 'OPFS' : 'FSA'
    throw new TypeError(`Cannot reopen a non-${label} task with the ${label} backend`)
  }
  if (!canReopenPersistedState(current.lifecycle)) {
    throw new DOMException('This download is no longer resumable', 'InvalidStateError')
  }
  return current as ReceiveTaskRecord & { readonly target: Extract<TaskTargetRecord, { readonly kind: Kind }> }
}

/**
 * Restores a reopened task's persisted metadata when startup aborts before
 * `TransferJob` activation, preserving the prior pause reason and durable file
 * coverage without touching retained bytes on disk or in OPFS.
 */
export async function restoreReopenedTaskRecord(
  prior: ReceiveTaskRecord,
  store: Pick<ReceiveStore, 'listTaskFiles' | 'putTask'>,
): Promise<ReceiveTaskRecord> {
  const {
    completedFiles,
    completedBytes,
    retainedBytes,
  } = summarizeStoredTaskFiles(await store.listTaskFiles(prior.taskId))
  const lifecycle = prior.lifecycle.kind === 'paused'
    ? Object.freeze({ ...prior.lifecycle, completedFiles, completedBytes, retainedBytes })
    : transitionReceiveState(prior.lifecycle, {
        kind: 'paused',
        reason: 'interrupted',
        completedFiles,
        completedBytes,
        retainedBytes,
      })
  const restored: ReceiveTaskRecord = Object.freeze({ ...prior, lifecycle })
  await store.putTask(restored)
  return restored
}
