import { linkAbortSignals } from '../../contracts/cancellation'
import type { PeerRecoveryClock } from './contract'
import { defaultICEEndpointPool } from '../ice-policy/defaults'
import { selectAttemptProfile, type ICEEndpointSource, type AttemptICEProfile } from '../ice-policy/endpoints'
import { ICEFactStore } from '../ice-policy/facts'
import type { PeerProviderFact } from './provider-facts'
import { PeerNetworkGeneration } from './network-generation'

// Local verification normally overlaps the relay handshake. A blocked cache must not stall ICE.
export const ICE_PREPARATION_BUDGET_MS = 100

type WaveSelection =
  | { readonly wave: number; readonly stage: 'primary'; readonly primary: AttemptICEProfile }
  | { readonly wave: number; readonly stage: 'settled'; readonly primary: AttemptICEProfile; readonly backupURLs: readonly string[] }

export class PeerProfilePlanner {
  readonly #source: ICEEndpointSource
  readonly #network: PeerNetworkGeneration
  #selection: WaveSelection | undefined
  readonly #facts: ICEFactStore

  constructor(source: ICEEndpointSource = defaultICEEndpointPool(), network = new PeerNetworkGeneration()) {
    this.#source = source
    this.#network = network
    this.#facts = new ICEFactStore(network.id)
  }

  get needsPreparation(): boolean { return 'localVerification' in this.#source }

  async prepare(clock: PeerRecoveryClock, signal: AbortSignal, waitBudgetMs: number): Promise<'ready' | 'timeout' | 'failed'> {
    if (!('localVerification' in this.#source)) return 'ready'
    const ready = this.#source.localVerification
    if (waitBudgetMs <= 0) {
      void ready.catch(() => undefined)
      return 'timeout'
    }
    const timer = linkAbortSignals(signal)
    try {
      return await Promise.race([
        ready.then(() => 'ready' as const),
        clock.sleep(Math.min(ICE_PREPARATION_BUDGET_MS, waitBudgetMs), timer.signal).then(() => 'timeout' as const),
      ])
    } catch {
      // A failed directory still leaves the shipped STUN endpoints available.
      return 'failed'
    } finally {
      timer.abort()
    }
  }

  networkChanged(now: number): void {
    this.#network.changed(now)
    this.#facts.setGeneration(this.#network.id)
  }

  select(wave: number, sequence: number, nowMs: number): AttemptICEProfile {
    const networkGenerationID = this.#network.id
    this.#facts.setGeneration(networkGenerationID)
    const pool = 'current' in this.#source ? this.#source.current() : this.#source
    // The browser exposes no reliable pre-gathering family inventory.
    const request = { networkGenerationID, waveID: String(wave), sequence, nowMs, ipv4: true, ipv6: true }
    const facts = this.#facts.snapshot()
    const selection = this.#selection
    if (selection?.wave !== wave) {
      const primary = selectAttemptProfile(pool, { ...request, usedURLs: [] }, facts)
      this.#selection = { wave, stage: 'primary', primary }
      return primary
    }
    // Recheck both groups against live trust and cooldowns without discovering new URLs.
    const reuse = (reuseURLs: readonly string[]) => selectAttemptProfile(pool, { ...request, reuseURLs }, facts)
    const { primary } = selection
    if (selection.stage === 'primary') {
      const backup = selectAttemptProfile(pool, {
        ...request, usedURLs: primary.urls, usedFailureDomains: primary.failureDomains,
      }, facts)
      this.#selection = { wave, stage: 'settled', primary, backupURLs: backup.urls }
      if (backup.urls.length) return backup
    } else if (selection.backupURLs.length) {
      const backup = reuse(selection.backupURLs)
      if (backup.urls.length) return backup
    }
    // A failed peer negotiation alone says nothing about the primary STUN servers.
    return reuse(primary.urls)
  }

  observe(profile: AttemptICEProfile, fact: PeerProviderFact, nowMs: number): void {
    if (fact.kind === 'ice-error') {
      this.#facts.setGeneration(this.#network.id)
      this.#facts.recordEndpointFailure(profile, fact.endpoint, nowMs)
    } else if (fact.kind === 'candidate' && fact.candidateType === 'srflx' && fact.disposition === 'accepted') {
      this.#facts.setGeneration(this.#network.id)
      this.#facts.recordProfile(profile, true, nowMs)
    }
  }
}
