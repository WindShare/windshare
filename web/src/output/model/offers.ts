import type { ArtifactKind, ResolvedArtifactSpec } from '../../transfer/selection'

/** Bounds in-memory Blob assembly, including the entire archive for ZIP downloads. */
export const PORTABLE_MAX_MIB = 64n

export type BrowserDownloadBackend = 'portable' | 'opfs'
export type SaveBackendKind = BrowserDownloadBackend | 'fsa'

/**
 * Distinguishes how each save backend preserves progress across interruptions:
 * - `none`: in-memory stream; progress is lost if the tab closes.
 * - `pause`: direct filesystem writes; pause, retry, long disconnects, and completed files survive,
 *   while an unexpected crash can still lose an uncheckpointed in-flight file.
 * - `continuous`: periodic in-place browser storage checkpoints for crash recovery.
 */
export type OfferResumeSupport = 'none' | 'pause' | 'continuous'

export type OfferUnavailableReason =
  | 'confirming'
  | 'selection-empty'
  | 'retry-required'
  | 'no-safe-destination'
  | 'portable-limit-exceeded'
  | 'storage-full'

/** A single file may need different packaging for browser handoff without changing its source identity. */
export type SingleFileArchive = Readonly<{ kind: 'apk-zip'; name: string }>

export interface SingleFileArchiveOffer {
  readonly kind: 'single-file'
  readonly label: SingleFileArchive
  readonly peakDiskBytes: bigint
}

/** A partially discovered tree only has a lower bound for ZIP admission, never a total disk estimate. */
export type ZipOffer = SingleFileArchiveOffer | Readonly<{ kind: 'tree'; peakDiskBytes: bigint | null }>

export interface FileDownloadPolicy {
  readonly portable: boolean
  readonly opfs: boolean
  readonly availableStorageBytes: bigint | null
  /** A ranking hint only. Browser identity cannot prove which app will take the download. */
  readonly preferredPackaging?: SingleFileArchive['kind']
}

export type ArtifactRoute = Readonly<{
  choiceId: string
  artifact: ResolvedArtifactSpec
  resumeSupport: OfferResumeSupport
  suggestedName: string
  estimatedBytes: bigint
}> & (
  | Readonly<{ artifactKind: 'zip-archive'; backend: BrowserDownloadBackend; archive: ZipOffer }>
  | Readonly<{ artifactKind: Exclude<ArtifactKind, 'zip-archive'>; backend: SaveBackendKind; archive?: never }>
)

export type ArtifactChoice = ArtifactRoute & Readonly<{ recommended: boolean }>

export type ArtifactOffers =
  | Readonly<{
      kind: 'confirming'
      epoch: bigint
      selectionKey: string
    }>
  | Readonly<{
      kind: 'retry-required'
      epoch: bigint
      selectionKey: string
    }>
  | Readonly<{
      kind: 'selection-empty'
      epoch: bigint
      selectionKey: string
    }>
  | Readonly<{
      kind: 'unavailable'
      epoch: bigint
      selectionKey: string
      reason: Exclude<OfferUnavailableReason, 'confirming' | 'selection-empty' | 'retry-required'>
    }>
  | Readonly<{
      kind: 'ready'
      epoch: bigint
      selectionKey: string
      primary: ArtifactChoice
      alternatives: readonly ArtifactChoice[]
    }>
