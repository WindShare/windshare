import { planArtifactOffers, type BrowserOutputCapabilities } from '../../output/backends/contract'
import type { ArtifactChoice } from '../../output/model'
import type {
  DownloadLaunchRequest, PickerFailure, SaveFailureReason, SaveRetryAction, SaveUnavailableReason, SaveUnavailableTrigger,
  WorkspaceFailure,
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

  begin(key: string): void {
    if (this.#key !== key) this.reset()
    this.#key = key
  }

  record(rejectedAt: number): { count: number; repeated: boolean } {
    this.#times = this.#times.filter(at => rejectedAt - at <= PICKER_ABORT_WINDOW_MS)
    this.#times.push(rejectedAt)
    const count = this.#times.length
    return { count, repeated: count >= PICKER_ABORT_THRESHOLD }
  }
}

export interface SaveFailures {
  readonly fsa?: PickerFailure
  readonly opfs?: WorkspaceFailure
}

export type FallbackPlan =
  | Readonly<{ kind: 'retry'; action: SaveRetryAction; choice: ArtifactChoice; failures: SaveFailures }>
  | Readonly<{ kind: 'unavailable'; reason: SaveUnavailableReason; trigger?: SaveUnavailableTrigger }>
  | Readonly<{ kind: 'none' }>

/** Failures belong to one explicit retry chain, even if the browser's quota estimate is stale. */
export function planSaveFallback(
  request: Pick<DownloadLaunchRequest, 'shape' | 'key' | 'choice'> & { readonly failures: SaveFailures },
  caps: BrowserOutputCapabilities,
  reason: SaveFailureReason,
): FallbackPlan {
  const failures: SaveFailures = reason === 'resumable-storage-full' || reason === 'resumable-storage-unavailable'
    ? { ...request.failures, opfs: reason }
    : { ...request.failures, fsa: reason }
  const offers = planArtifactOffers({
    epoch: 0n,
    selectionKey: request.key,
    shape: request.shape,
    capabilities: {
      ...caps,
      directoryPicker: failures.fsa === 'folder-picker-unavailable' ? 'unavailable' : caps.directoryPicker,
      opfs: caps.opfs && failures.opfs === undefined,
    },
  })
  if (offers.kind === 'unavailable') {
    return exhaustedRoutes(caps, failures, reason, offers.reason)
  }
  if (offers.kind !== 'ready') return { kind: 'none' }
  // The initial unsupported open already replans the primary action. In a retry chain
  // the primary may still point to the dismissed picker, so offer the remaining route.
  if (reason === 'resumable-storage-unavailable' && !failures.fsa) return { kind: 'none' }

  // Dismissal leaves the picker usable as a last resort. Plan it from the original
  // selection so a failed ZIP retry can switch back to the correct file or tree.
  const untried = [offers.primary, ...offers.alternatives].filter(choice => choice.backend !== 'fsa' || !failures.fsa)
  // Prefer the user's chosen output format when only its storage backend failed.
  const choice = untried.find(candidate => candidate.artifactKind === request.choice.artifactKind) ?? untried[0]
  return choice === undefined
    ? { kind: 'retry', action: 'reselect-folder', choice: offers.primary, failures }
    : { kind: 'retry', action: 'switch-method', choice, failures }
}

function exhaustedRoutes(
  caps: BrowserOutputCapabilities,
  failures: SaveFailures,
  lastFailure: SaveFailureReason,
  limit: SaveUnavailableReason,
): FallbackPlan {
  // With no prior picker failure the native quota fault already carries the right guidance.
  if (lastFailure === 'resumable-storage-full' && failures.fsa === undefined) return { kind: 'none' }
  // Removing OPFS from the planner hides the quota limit when storage.estimate() is stale.
  const reason = failures.opfs === 'resumable-storage-full' && caps.opfs ? 'storage-full' : limit
  if (lastFailure === 'folder-picker-unavailable' || lastFailure === 'resumable-storage-unavailable') {
    return { kind: 'unavailable', reason, trigger: lastFailure }
  }
  return { kind: 'unavailable', reason }
}
