import { linkAbortSignals } from '../../contracts/cancellation'
import type { PeerRecoveryClock } from './contract'
import { defaultICEEndpointPool } from '../ice-policy/defaults'
import { selectAttemptProfile, ICEEndpointPool, type ICEEndpointSource, type AttemptICEProfile } from '../ice-policy/endpoints'
import { ICEFactStore } from '../ice-policy/facts'
import type { PeerProviderFact } from './provider-facts'
import { PeerNetworkGeneration } from './network-generation'

// Local verification normally overlaps the relay handshake. A blocked cache must not stall ICE.
export const ICE_PREPARATION_BUDGET_MS = 100

export class PeerProfilePlanner {
  readonly #prepare: (() => Promise<void>) | undefined
  readonly #pool: () => ICEEndpointPool
  readonly #network: PeerNetworkGeneration
  #wave = 0
  #usedEndpointIDs: string[] = []
  #usedFailureDomains: string[] = []
  #selected: AttemptICEProfile | undefined
  #rotationConsidered = false
  readonly #facts: ICEFactStore

  constructor(source: ICEEndpointSource = defaultICEEndpointPool(), network = new PeerNetworkGeneration()) {
    this.#prepare = source instanceof ICEEndpointPool ? undefined : source.prepare
    this.#pool = source instanceof ICEEndpointPool ? () => source : source.current
    this.#network = network
    this.#facts = new ICEFactStore(network.id)
  }

  get needsPreparation(): boolean { return this.#prepare !== undefined }

  async prepare(clock: PeerRecoveryClock, signal: AbortSignal, waitBudgetMs: number): Promise<'ready' | 'timeout' | 'failed'> {
    if (!this.#prepare) return 'ready'
    const timer = linkAbortSignals(signal)
    try {
      const ready = this.#prepare()
      if (waitBudgetMs <= 0) {
        void ready.catch(() => undefined)
        return 'timeout'
      }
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
    if (this.#wave !== wave) {
      this.#wave = wave
      this.#usedEndpointIDs = []
      this.#usedFailureDomains = []
      this.#selected = undefined
      this.#rotationConsidered = false
    }
    const pool = this.#pool()
    if (this.#selected !== undefined && this.#rotationConsidered) {
      return this.#reuse(pool, wave, sequence, nowMs)
    }
    this.#rotationConsidered = this.#selected !== undefined
    const profile = selectAttemptProfile(pool, {
      networkGenerationID: this.#network.id, waveID: String(wave),
      sequence, nowMs, usedEndpointIDs: this.#usedEndpointIDs,
      usedFailureDomains: this.#usedFailureDomains, ipv4: true, ipv6: true,
    }, this.#facts.snapshot())
    this.#usedEndpointIDs.push(...profile.endpointIDs)
    this.#usedFailureDomains.push(...profile.failureDomains)
    if (this.#selected === undefined || profile.endpointIDs.length > 0) this.#selected = profile
    return this.#reuse(pool, wave, sequence, nowMs)
  }

  #reuse(source: ICEEndpointPool, wave: number, sequence: number, nowMs: number): AttemptICEProfile {
    // Footprint limits govern discovery of alternatives, never permission to reuse
    // the chosen profile. Only attributable failures can cool an endpoint down.
    const pool = new ICEEndpointPool(source.endpoints.filter((endpoint) =>
      this.#selected!.endpointIDs.includes(endpoint.id)))
    return selectAttemptProfile(pool, { networkGenerationID: this.#network.id,
      waveID: String(wave), sequence, nowMs, usedEndpointIDs: [], ipv4: true, ipv6: true },
    this.#facts.snapshot())
  }

  observe(profile: AttemptICEProfile, fact: PeerProviderFact, nowMs: number): void {
    if (fact.kind === 'ice-error') {
      const index = profile.urls.indexOf(fact.endpoint)
      const endpointID = profile.endpointIDs[index]
      if (endpointID !== undefined) this.#facts.recordEndpointFailure(profile, endpointID, nowMs)
    } else if (fact.kind === 'candidate' && fact.candidateType === 'srflx' && fact.disposition === 'accepted') {
      this.#facts.recordProfile(profile, true, nowMs)
    }
  }
}
