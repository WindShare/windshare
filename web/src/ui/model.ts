import type {
  ReceiveBlockReason,
  RetainedInventorySnapshot,
  SaveFailureReason,
  SaveRetryAction,
  SaveUnavailableReason,
  SaveUnavailableTrigger,
} from '../application/receive/contracts'
import type { SourceChangeScope } from '../transfer/fault'
import type { OutputPresentationSnapshot } from './output'

export type ReceiverPhase = 'idle' | 'joining' | 'browsing' | 'failed'

export type ReceiverIdleReason = 'initial' | 'cancelled' | 'enter-another'

export interface BrowseRow {
  readonly id: string
  readonly kind: 'directory' | 'file'
  readonly name: string
  readonly expectedSize?: bigint
  readonly selection: 'selected' | 'unselected' | 'mixed'
}

export interface Breadcrumb {
  readonly id: string
  readonly name: string | null
}

export interface ReceiverProgress {
  readonly receivedObjectBytes: bigint
  readonly materializedBytes: bigint
  readonly discoveredFiles: number
  readonly discoveredBytes: bigint
  readonly writtenBytes: bigint
  readonly completedFiles: number
  readonly completedBytes: bigint
  readonly fileErrors: number
  readonly selectionErrors: number
  readonly contentLanes: number
  readonly discovery: 'open' | 'complete' | 'failed'
  readonly failedDirectories: number
  readonly sourceOmittedEntries: bigint
  readonly capacityWaitingFiles: number
  readonly capacityAccumulatedWaitMilliseconds: number
  readonly capacityWaitAttempts: number
  readonly capacityWaitVisible: boolean
  readonly bandwidthWaitVisible: boolean
  readonly transferJobId: string
  readonly outputSessionId?: string
}

export type PreviewSnapshot =
  | { readonly state: 'idle' }
  | { readonly state: 'loading'; readonly fileId: string; readonly name: string }
  | {
      readonly state: 'image'
      readonly fileId: string
      readonly name: string
      readonly url: string
      readonly presentationId: number
      readonly mimeType: string
      readonly width: number
      readonly height: number
    }
  | {
      readonly state: 'video'
      readonly fileId: string
      readonly name: string
      readonly url: string
      readonly presentationId: number
      readonly mimeType: string
      readonly width: number
      readonly height: number
      readonly durationSeconds: number
      readonly requestedSeconds: number
      readonly decodeSeconds: number
      readonly seeking: boolean
      readonly failure: string | null
    }
  | { readonly state: 'error'; readonly fileId: string; readonly name: string; readonly failure: ReceiverFailure }

export type ShareIdentity =
  | Readonly<{ kind: 'photo' | 'video' | 'file'; shareInstance: string; name: string; file: BrowseRow }>
  | Readonly<{ kind: 'browser'; shareInstance: string; name: string | null; homeDirectoryId: string; singleFolder: boolean }>

export type BrowseState =
  | Readonly<{ kind: 'idle' | 'ready'; error: null }>
  | Readonly<{ kind: 'loading'; directoryName: string | null; discoveredEntries?: bigint; error: null }>
  | Readonly<{ kind: 'failed'; error: ReceiverFailure }>

export type ReplacementStatus =
  | 'selected'
  | Readonly<{ kind: 'finding'; path: string }>

export interface SelectionDraft {
  readonly mode: 'scope' | 'selection'
  readonly scope: 'whole-share' | 'current-folder' | 'selected'
  readonly label: import('../output/model/operation-display').ReceiveObjectLabel
  readonly excludedItems: number
  readonly empty: boolean
}

export type ShareJoinFailure = Readonly<{
  kind: 'open' | 'shareEnded' | 'invalidLink' | 'secureContext' | 'relayAccessDenied' | 'browserCatalogLimit'
  detail: string
}>

export type ShareSwitchFailure = Readonly<{
  kind: 'share-switch-failed'
  attemptedShareId: string | null
  cause: ShareJoinFailure
}>

export type ReceiverFailure =
  | string
  | ShareJoinFailure
  | ShareSwitchFailure
  | Readonly<{ kind: 'blocked'; reason: ReceiveBlockReason }>
  | Readonly<{ kind: 'save-unavailable'; reason: SaveUnavailableReason; trigger?: SaveUnavailableTrigger }>
  | Readonly<{
      kind: 'save-start-failed'
      targetName: string
      reason: SaveFailureReason
    }>
  | Readonly<{
      kind: 'save-retry'
      attemptId: string
      reason: SaveFailureReason
      targetName: string
      action: SaveRetryAction
      choice: import('../output/model').ArtifactChoice
    }>
  | Readonly<{ kind: 'source-changed'; scope: SourceChangeScope }>
  | Readonly<{ kind: 'replacement-not-found'; path: string }>
  | Readonly<{ kind: 'restore-target-missing'; directoryLabel: string }>
  | Readonly<{ kind: 'permissionDenied' | 'shareCatalogLimit'; detail: string }>

/**
 * Failures where downloading the original file from the current share link is
 * futile because relay access is denied or the source has already changed.
 */
export function suppressesPreviewOriginalDownload(failure: ReceiverFailure): boolean {
  return typeof failure !== 'string' &&
    (failure.kind === 'shareEnded' || failure.kind === 'relayAccessDenied' || failure.kind === 'source-changed')
}

export interface LocalChoiceAdmission {
  readonly choiceId: string
  readonly allowed: boolean
  readonly reason: ReceiveBlockReason | null
}

export interface StartAdmission {
  readonly allowed: boolean
  readonly reason: ReceiveBlockReason | null
  readonly canReleaseCurrent: boolean
  readonly localChoice: LocalChoiceAdmission | null
}

export type ReceiverConnection =
  | import('../receiver/connection-state').ReceiverConnectionSnapshot
  | Readonly<{
      kind: 'idle'
      join?: import('../receiver/initial-join').InitialJoinState
    }>

export interface ReceiverSnapshot {
  readonly connection: ReceiverConnection
  readonly joinSessionId: number
  readonly publicShareId: string | null
  readonly share: ShareIdentity | null
  readonly browse: BrowseState
  readonly draft: SelectionDraft
  readonly startAdmission: StartAdmission
  readonly activeReceiveOperationId: string | null
  readonly taskDisplay: import('../output/model/operation-display').ReceiveOperationDisplay | null
  readonly pathActivity: import('../receiver/path-activity').ReceiverPathActivitySnapshot
  readonly phase: ReceiverPhase
  readonly idleReason: ReceiverIdleReason | null
  readonly replacementStatus: ReplacementStatus | null
  readonly error: ReceiverFailure | null
  readonly rows: readonly BrowseRow[]
  readonly breadcrumbs: readonly Breadcrumb[]
  readonly pageIndex: number
  readonly pageCount: number
  readonly omittedCount: bigint
  readonly selectedVisibleFiles: number
  readonly selectedVisibleBytes: bigint
  readonly directoryRetryable: boolean
  readonly progress: ReceiverProgress
  readonly preview: PreviewSnapshot
  readonly output: OutputPresentationSnapshot
  readonly retained: RetainedInventorySnapshot
}

export const EMPTY_PROGRESS: ReceiverProgress = Object.freeze({
  materializedBytes: 0n,
  discoveredFiles: 0,
  discoveredBytes: 0n,
  receivedObjectBytes: 0n,
  writtenBytes: 0n,
  completedFiles: 0,
  completedBytes: 0n,
  fileErrors: 0,
  selectionErrors: 0,
  contentLanes: 0,
  discovery: 'open',
  failedDirectories: 0,
  sourceOmittedEntries: 0n,
  capacityWaitingFiles: 0,
  capacityAccumulatedWaitMilliseconds: 0,
  capacityWaitAttempts: 0,
  capacityWaitVisible: false,
  bandwidthWaitVisible: false,
  transferJobId: '',
})

export const EMPTY_PREVIEW: PreviewSnapshot = Object.freeze({ state: 'idle' })
