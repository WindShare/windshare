import { planArtifactOffers, type BrowserOutputCapabilities } from '../../output/backends/contract'
import type { ArtifactChoice } from '../../output/model'
import type {
  DownloadLaunchRequest, PickerFailure, SaveFailureReason, SaveUnavailableReason, SaveUnavailableTrigger, WorkspaceFailure,
} from './contracts'

// Some hosts use a standard browser user agent. A burst can warrant a suggestion
// for this download, but cannot establish that the picker is unsupported.
const PICKER_ABORT_THRESHOLD = 3
export const PICKER_ABORT_WINDOW_MS = 5_000

export class PickerAbortHistory {
  #key: string | undefined
  #times: number[] = []

  reset(): void {
    this.#key = undefined
    this.#times = []
  }

  record(key: string, rejectedAt: number): { count: number; repeated: boolean } {
    if (this.#key !== key) this.reset()
    this.#key = key
    this.#times = this.#times.filter(at => rejectedAt - at <= PICKER_ABORT_WINDOW_MS)
    this.#times.push(rejectedAt)
    const count = this.#times.length
    return { count, repeated: count >= PICKER_ABORT_THRESHOLD }
  }
}

export interface SaveExclusions {
  readonly fsa?: PickerFailure
  readonly opfs?: WorkspaceFailure
}

export type FallbackPlan =
  | Readonly<{ kind: 'alternative'; choice: ArtifactChoice; exclusions: SaveExclusions }>
  | Readonly<{ kind: 'retry-folder' }>
  | Readonly<{ kind: 'unavailable'; reason: SaveUnavailableReason; trigger?: SaveUnavailableTrigger }>
  | Readonly<{ kind: 'none' }>

/** Exclusions belong to one explicit retry chain, even if the browser's quota estimate is stale. */
export function planSaveFallback(
  request: Pick<DownloadLaunchRequest, 'shape' | 'key' | 'choice'> & { readonly exclusions: SaveExclusions },
  caps: BrowserOutputCapabilities,
  reason: SaveFailureReason,
): FallbackPlan {
  const exclusions: SaveExclusions = reason === 'resumable-storage-full' || reason === 'resumable-storage-unavailable'
    ? { ...request.exclusions, opfs: reason }
    : { ...request.exclusions, fsa: reason }
  const offers = planArtifactOffers({
    epoch: 0n,
    selectionKey: request.key,
    shape: request.shape,
    capabilities: {
      ...caps,
      directoryPicker: exclusions.fsa ? 'unavailable' : caps.directoryPicker,
      opfs: caps.opfs && exclusions.opfs === undefined,
    },
  })
  if (offers.kind === 'unavailable') {
    return exhaustedRoutes(caps, exclusions, reason, offers.reason)
  }
  if (offers.kind !== 'ready') return { kind: 'none' }
  // The initial unsupported open already replans the primary action. In a retry chain
  // the primary may still point to the dismissed picker, so offer the remaining route.
  if (reason === 'resumable-storage-unavailable' && !exclusions.fsa) return { kind: 'none' }

  // Prefer the user's chosen output format when only its storage backend failed.
  const choice = [offers.primary, ...offers.alternatives].find(
    candidate => candidate.artifactKind === request.choice.artifactKind,
  ) ?? offers.primary
  return { kind: 'alternative', choice, exclusions }
}

function exhaustedRoutes(
  caps: BrowserOutputCapabilities,
  exclusions: SaveExclusions,
  lastFailure: SaveFailureReason,
  limit: SaveUnavailableReason,
): FallbackPlan {
  // A dismissed picker is still a valid manual destination, even after a failed ZIP retry.
  if (exclusions.fsa === 'folder-not-selected' && caps.directoryPicker !== 'unavailable') {
    return { kind: 'retry-folder' }
  }
  // With no prior picker failure the native quota fault already carries the right guidance.
  if (lastFailure === 'resumable-storage-full' && exclusions.fsa === undefined) return { kind: 'none' }
  // Removing OPFS from the planner hides the quota limit when storage.estimate() is stale.
  const reason = exclusions.opfs === 'resumable-storage-full' && caps.opfs ? 'storage-full' : limit
  if (lastFailure === 'folder-picker-unavailable' || lastFailure === 'resumable-storage-unavailable') {
    return { kind: 'unavailable', reason, trigger: lastFailure }
  }
  return { kind: 'unavailable', reason }
}
