import { linkAbortSignals } from '../../contracts/cancellation'
import type { PeerRecoveryClock } from './contract'
import { defaultICEEndpointPool } from '../ice-policy/defaults'
import { selectAttemptProfile, type ICEEndpointSource, type AttemptICEProfile } from '../ice-policy/endpoints'
import { ICEFactStore } from '../ice-policy/facts'
import type { PeerProviderFact } from './provider-facts'
import { PeerNetworkGeneration } from './network-generation'

// Local verification normally overlaps the relay handshake. A blocked cache must not stall ICE.
export const ICE_PREPARATION_BUDGET_MS = 100

export class PeerProfilePlanner {
  readonly #source: ICEEndpointSource
  readonly #network: PeerNetworkGeneration
  #wave = 0
  #selection: { stage: 'primary' | 'settled'; profile: AttemptICEProfile } | undefined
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
    if (this.#wave !== wave) {
      this.#wave = wave
      this.#selection = undefined
    }
    const pool = 'current' in this.#source ? this.#source.current() : this.#source
    // The browser exposes no reliable pre-gathering family inventory.
    const request = { networkGenerationID, waveID: String(wave), sequence, nowMs, ipv4: true, ipv6: true }
    const facts = this.#facts.snapshot()
    if (!this.#selection) {
      const profile = selectAttemptProfile(pool, { ...request, usedURLs: [] }, facts)
      this.#selection = { stage: 'primary', profile }
      return profile
    }
    const { stage, profile } = this.#selection
    if (stage === 'primary') {
      const backup = selectAttemptProfile(pool, {
        ...request, usedURLs: profile.urls, usedFailureDomains: profile.failureDomains,
      }, facts)
      this.#selection = { stage: 'settled', profile: backup.urls.length ? backup : profile }
      if (backup.urls.length) return backup
    }
    // A retry can reuse the chosen targets, but cannot expand the wave's footprint
    // if the directory changed or an ID was reassigned in the meantime.
    return selectAttemptProfile(pool, { ...request, reuseURLs: profile.urls }, facts)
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
