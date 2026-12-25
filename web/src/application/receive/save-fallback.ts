import { planArtifactOffers, type BrowserOutputCapabilities } from '../../output/backends/contract'
import type { ArtifactChoice } from '../../output/model'
import type { DownloadLaunchRequest, SaveAlternativeReason, SaveUnavailableReason, SaveUnavailableTrigger } from './contracts'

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
  readonly fsa?: SaveUnavailableTrigger
  readonly opfs?: 'resumable-storage-full' | 'opfs-unsupported'
}

type FallbackPlan =
  | Readonly<{ kind: 'alternative'; reason: SaveAlternativeReason; choice: ArtifactChoice; exclusions: SaveExclusions }>
  | Readonly<{ kind: 'unavailable'; reason: SaveUnavailableReason; trigger?: SaveUnavailableTrigger }>
  | Readonly<{ kind: 'none' }>

/** Exclusions belong to one explicit retry chain, even if the browser's quota estimate is stale. */
export function planSaveFallback(
  request: Pick<DownloadLaunchRequest, 'shape' | 'key' | 'choice'> & { readonly exclusions: SaveExclusions },
  caps: BrowserOutputCapabilities,
  reason: SaveAlternativeReason | 'opfs-unsupported',
): FallbackPlan {
  const exclusions: SaveExclusions = reason === 'resumable-storage-full' || reason === 'opfs-unsupported'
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
    // With no alternative or prior picker failure, the original quota fault
    // already carries the right guidance and preserves its native cause.
    if (reason === 'resumable-storage-full' && exclusions.fsa === undefined) return { kind: 'none' }
    // Keep the ZIP/storage limit separate from whether a manual folder retry is possible.
    const unavailable = exclusions.opfs === 'resumable-storage-full' && caps.opfs ? 'storage-full' : offers.reason
    return { kind: 'unavailable', reason: unavailable, ...(exclusions.fsa && { trigger: exclusions.fsa }) }
  }
  if (offers.kind !== 'ready' || reason === 'opfs-unsupported') return { kind: 'none' }

  // Prefer the user's chosen output format when only its storage backend failed.
  const choice = [offers.primary, ...offers.alternatives].find(
    candidate => candidate.artifactKind === request.choice.artifactKind,
  ) ?? offers.primary
  return { kind: 'alternative', reason, choice, exclusions }
}
