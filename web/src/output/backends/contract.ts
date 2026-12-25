import type { ArtifactChoice, ArtifactOffers, FileDownloadPolicy, OfferResumeSupport, SaveBackendKind } from '../model/offers'
import type { ReceiveOperationDisplay } from '../model/operation-display'
import { emitOutputTrace, type OutputTraceSource } from '../diagnostics'
import type { NativeSupportProbeResult } from '../native-object/contracts'
import { probeNativeObjectSupport, type NativeSupportRuntime } from '../native-object/support'
import type { SelectionShape } from '../../transfer/discovery'
import type { TransferFileRequest, TransferOutputSession } from '../../transfer/output-port'
import type { ResolvedArtifactSpec, SelectionSpec } from '../../transfer/selection'
import { transitionReceiveState, type ReceiveLifecycleState, type SafeRenamedSummary } from '../../transfer/state'
import type { RecoveryScope } from '../../transfer/recovery-scope'
import type { SettledTransferJobResult } from '../../transfer/job'
import type { ReceiveStore } from '../store/database'
import { summarizeStoredTaskFiles, type ReceiveTaskRecord, type StoredTaskFileSummary, type TaskTargetRecord } from '../store/types'
import { singleFileZipBytes } from '../zip/policy'
import type { DirectoryPickerWindow } from './directory-picker'
import {
  browserHandoffProfile,
  singleFileArchive,
  supportsBrowserDownload,
  type BrowserDownloadWindow,
} from './browser-handoff'

const MEBIBYTE = 1024n * 1024n

/** Small complete single files prefer an instant browser download without picker/OPFS ceremony. */
export const SMALL_FILE_PORTABLE_THRESHOLD_BYTES = 16n * MEBIBYTE
/** Portable in-memory Blob assembly is capped to protect browser tab memory. */
export const PORTABLE_MAX_BYTES = 64n * MEBIBYTE
/** Shared diagnostic detail when single-file settlement sees `completed` without any committed file. */
export const MISSING_COMMITTED_FILE_MESSAGE = 'Missing committed browser file'

const ANDROID_WEBVIEW = /\bAndroid\b.*(?:;\s*wv\b|\bVia\/)/i

export function hasUnverifiedDirectoryPicker(userAgent = ''): boolean {
  // Android WebView delegates folder selection to the host app, which often aborts without showing a dialog.
  return ANDROID_WEBVIEW.test(userAgent)
}

export interface BrowserOutputWindow extends BrowserDownloadWindow, NativeSupportRuntime, DirectoryPickerWindow {
  readonly indexedDB?: IDBFactory
  readonly navigator?: {
    readonly userAgent?: string
    readonly locks?: LockManager
    readonly storage?: StorageManager
  }
}

export type DirectoryPickerCapability = 'unavailable' | 'unverified' | 'available'

export interface BrowserOutputCapabilities extends FileDownloadPolicy {
  readonly indexedDb: boolean
  /**
   * Directory picker capability usable by the FSA save backend (requires both
   * IndexedDB for task persistence and `showDirectoryPicker`):
   * - `unavailable`: API/IndexedDB missing, or runtime proved the picker cannot open.
   * - `unverified`: exposed on an Android WebView bridge whose host may abort without showing a dialog.
   * - `available`: standard host, or an unverified host that already returned a directory handle.
   */
  readonly directoryPicker: DirectoryPickerCapability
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

/** Active and parked tasks must agree on which local results survive a confirmed stop.
 * The caller handles a committed single file before settling incomplete output. */
export function stoppedShareLifecycle(
  current: ReceiveLifecycleState,
  backend: 'fsa' | 'opfs',
  stored: StoredTaskFileSummary,
  result?: SettledTransferJobResult,
): ReceiveLifecycleState {
  const contentWarning = result?.contentWarning ?? current.contentWarning ?? null
  const cleanup = backend === 'fsa' && (stored.hasUnfinished || stored.fileCount === 0n)
    ? { cleanupPending: true as const } : {}
  if (stored.completedFiles === 0n) {
    return transitionReceiveState(current, { kind: 'failed', reason: 'share-stopped', contentWarning, ...cleanup })
  }
  return transitionReceiveState(current, {
    kind: 'partial', reason: 'share-stopped',
    savedFiles: stored.completedFiles, contentWarning, ...cleanup,
    failedFiles: result === undefined ? stored.fileCount - stored.completedFiles : result.failedFiles + result.failedDirectories,
  })
}

/** Restricted browser contexts (e.g. private iframes) throw SecurityError on the `indexedDB` getter itself. */
export function safeIndexedDB(windowPort: BrowserOutputWindow): IDBFactory | undefined {
  try {
    return windowPort.indexedDB
  } catch {
    return undefined
  }
}

function probeDirectoryPickerCapability(
  indexedDb: boolean,
  windowPort: BrowserOutputWindow,
): DirectoryPickerCapability {
  if (!indexedDb || typeof windowPort.showDirectoryPicker !== 'function') return 'unavailable'
  return hasUnverifiedDirectoryPicker(windowPort.navigator?.userAgent) ? 'unverified' : 'available'
}

export async function probeBrowserOutputCapabilities(
  windowPort: BrowserOutputWindow,
  signal?: AbortSignal,
  trace?: OutputTraceSource,
): Promise<BrowserOutputCapabilities> {
  signal?.throwIfAborted()
  const indexedDb = typeof safeIndexedDB(windowPort)?.open === 'function'
  const portable = supportsBrowserDownload(windowPort)
  const directoryPicker = probeDirectoryPickerCapability(indexedDb, windowPort)
  const navigator = portable ? windowPort.navigator : undefined
  const base = Object.freeze({
    indexedDb, directoryPicker, portable, opfs: false, availableStorageBytes: null,
    ...browserHandoffProfile(navigator?.userAgent),
  })
  if (!indexedDb || !portable) return base
  const storage = navigator?.storage
  if (typeof storage?.getDirectory !== 'function') {
    traceOpfsProbeUnsupported(trace, Object.freeze({ stage: 'window_storage' }))
    return base
  }
  const outcome = await probeNativeObjectSupport(windowPort, signal)
  signal?.throwIfAborted()
  if (!outcome.supported) {
    traceOpfsProbeUnsupported(trace, outcome)
    return base
  }
  const availableStorageBytes = await estimateAvailableBytes(storage)
  signal?.throwIfAborted()
  return Object.freeze({ ...base, opfs: true, availableStorageBytes })
}

function traceOpfsProbeUnsupported(
  trace: OutputTraceSource | undefined,
  outcome: Readonly<{
    stage: Extract<NativeSupportProbeResult, { readonly supported: false }>['stage'] | 'window_storage'
    errorClass?: Extract<NativeSupportProbeResult, { readonly supported: false }>['errorClass']
  }>,
): void {
  emitOutputTrace(trace, 'output_reservation', {
    backend: 'origin_private',
    transition: 'opfs_probe_unsupported',
    stage: outcome.stage,
    ...(outcome.errorClass === undefined ? {} : { error_class: outcome.errorClass }),
  })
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
  const original: ResolvedArtifactSpec = Object.freeze({
    kind: 'original-file',
    name: shape.file.name,
    rootPath: Object.freeze(shape.sourcePath.slice(0, -1)),
    singleFileId: shape.file.idText,
    singleFilePath: shape.sourcePath,
    singleFileSize: shape.exactBytes,
  })
  const backends = fileDownloadBackends(caps, shape.exactBytes)
  const hasDirectoryPicker = caps.directoryPicker !== 'unavailable'
  if (backends.length === 0 && !hasDirectoryPicker) {
    return Object.freeze({
      kind: 'unavailable',
      epoch,
      selectionKey,
      reason: unavailableOfferReason(caps, shape.exactBytes),
    })
  }

  const direct = backends.map(backend => makeChoice(`${backend}:file`, backend, original, shape.exactBytes))
  if (hasDirectoryPicker) {
    const folder = Object.freeze({ ...original, kind: 'directory-tree' as const })
    direct.push(makeChoice('fsa:file', 'fsa', folder, shape.exactBytes))
  }

  const plan = planSingleFileArchive(original.name, shape.exactBytes, caps)
  if (plan === null) return readyOffers(epoch, selectionKey, direct)
  const artifact = Object.freeze({ ...original, kind: 'zip-archive' as const, name: plan.name })
  const archives = plan.routes.map(({ backend, offer }) => ({
    ...makeChoice(`${backend}:zip`, backend, artifact, plan.bytes),
    singleFileArchive: offer,
  }))
  return readyOffers(epoch, selectionKey, plan.recommended ? [...archives, ...direct] : [...direct, ...archives])
}

function fileDownloadBackends(caps: FileDownloadPolicy, bytes: bigint): ('portable' | 'opfs')[] {
  const backends: ('portable' | 'opfs')[] = []
  if (caps.portable && bytes <= PORTABLE_MAX_BYTES) backends.push('portable')
  if (fitsOpfs(caps, bytes)) {
    if (bytes <= SMALL_FILE_PORTABLE_THRESHOLD_BYTES) backends.push('opfs')
    else backends.unshift('opfs')
  }
  return backends
}

/** The shortcut skips the picker. Expose only the archive it would actually produce. */
export function shortcutArchiveResolver(policy: FileDownloadPolicy) {
  if (policy.preferredPackaging === undefined) return null
  return (name: string, fileBytes: bigint) => {
    const plan = planSingleFileArchive(name, fileBytes, policy)
    return plan?.recommended ? plan.routes[0]!.offer : null
  }
}

function planSingleFileArchive(name: string, fileBytes: bigint, policy: FileDownloadPolicy) {
  const archive = singleFileArchive(name)
  if (archive === null) return null
  // A raw file may fit exactly while the ZIP headers push the archive over the limit.
  const bytes = singleFileZipBytes(name, fileBytes)
  const backends = fileDownloadBackends(policy, bytes)
  if (backends.length === 0) return null
  // Browser quota only covers the workspace. Export and extraction can share
  // its physical disk, but charging them against origin quota would hide valid routes.
  const routes = backends.map(backend => {
    const retainedBytes = backend === 'opfs' ? bytes : 0n
    const offer = Object.freeze({ label: archive, peakDiskBytes: retainedBytes + bytes + fileBytes })
    return { backend, offer }
  })
  return { name: archive.name, routes, bytes, recommended: policy.preferredPackaging === archive.kind }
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

  const choices: ArtifactRoute[] = []
  const zip = selectTreeZipChoice(shape, caps, zipArtifact)
  if (zip !== null) choices.push(zip)
  if (shouldOfferQuickPortableZip(shape, caps, zip)) {
    choices.push(makeChoice('portable:zip', 'portable', zipArtifact, shape.knownBytes))
  }
  switch (caps.directoryPicker) {
    case 'available':
      choices.unshift(makeChoice('fsa:tree', 'fsa', folderArtifact, shape.knownBytes))
      break
    case 'unverified':
      choices.push(makeChoice('fsa:tree', 'fsa', folderArtifact, shape.knownBytes))
      break
    case 'unavailable':
      break
  }

  if (choices.length === 0) {
    return Object.freeze({
      kind: 'unavailable',
      epoch,
      selectionKey,
      reason: unavailableOfferReason(caps, shape.knownBytes),
    })
  }

  return readyOffers(epoch, selectionKey, choices)
}

type ArtifactRoute = Omit<ArtifactChoice, 'recommended'>

function readyOffers(epoch: bigint, selectionKey: string, routes: readonly ArtifactRoute[]): ArtifactOffers {
  // The first route for each format leads its group in the picker. Only the first overall is recommended.
  const choices = routes.map((route, index) => Object.freeze({ ...route, recommended: index === 0 }))
  return Object.freeze({
    kind: 'ready', epoch, selectionKey,
    primary: choices[0]!,
    alternatives: Object.freeze(choices.slice(1)),
  })
}

function selectTreeZipChoice(
  shape: Extract<SelectionShape, { kind: 'tree' }>,
  caps: BrowserOutputCapabilities,
  zipArtifact: ResolvedArtifactSpec,
): ArtifactRoute | null {
  if (fitsOpfs(caps, shape.knownBytes)) {
    return makeChoice('opfs:zip', 'opfs', zipArtifact, shape.knownBytes)
  }
  // knownBytes is a monotonic lower bound, so reject portable ZIP as soon as it exceeds the cap.
  if (caps.portable && shape.knownBytes <= PORTABLE_MAX_BYTES) {
    return makeChoice('portable:zip', 'portable', zipArtifact, shape.knownBytes)
  }
  return null
}

function shouldOfferQuickPortableZip(
  shape: Extract<SelectionShape, { kind: 'tree' }>,
  caps: BrowserOutputCapabilities,
  zip: ArtifactRoute | null,
): boolean {
  return caps.opfs && caps.portable && zip?.backend === 'opfs' &&
    shape.complete && shape.knownBytes <= SMALL_FILE_PORTABLE_THRESHOLD_BYTES
}

function fitsOpfs(caps: FileDownloadPolicy, bytes: bigint): boolean {
  return caps.opfs && (caps.availableStorageBytes === null || bytes <= caps.availableStorageBytes)
}

function unavailableOfferReason(
  caps: BrowserOutputCapabilities,
  bytes: bigint,
): 'storage-full' | 'portable-limit-exceeded' | 'no-safe-destination' {
  if (caps.opfs && !fitsOpfs(caps, bytes)) return 'storage-full'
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
  estimatedBytes: bigint,
): ArtifactRoute {
  return {
    choiceId,
    backend,
    artifactKind: artifact.kind,
    artifact,
    resumeSupport: resumeSupportForBackend(backend),
    suggestedName: artifact.name,
    estimatedBytes,
  }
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
  readonly recoveryScope?: RecoveryScope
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
  // A single file's root is its parent for discovery only. Never include that parent in the archive.
  const archiveRoot = artifact.singleFileId === undefined ? artifact.rootPath?.at(-1) : undefined
  if (archiveRoot === undefined) {
    return relativePath.length > 0 ? relativePath : undefined
  }
  return Object.freeze([archiveRoot, ...relativePath])
}

export function resolveZipFilePath(
  artifact: ResolvedArtifactSpec,
  request: TransferFileRequest,
): readonly string[] {
  // Discovery can finish after a single-file offer was accepted. Both writers
  // must enforce that offer before allocating a slot or emitting a header.
  if (artifact.singleFileId !== undefined) {
    const name = artifact.singleFilePath?.at(-1)
    if (request.fileId !== artifact.singleFileId || request.path.length !== 1 ||
        (name !== undefined && request.path[0] !== name)) {
      throw new TypeError('ZIP member does not match the selected file')
    }
  }
  const path = resolveZipEntryPath(artifact, request.path)
  if (path === undefined) throw new TypeError('ZIP file entry requires a non-empty path')
  return path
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
