import type { LaneSet } from '../content/lane-set'
import type { TURNGrant, TURNMode } from '../protocol/turn-control'
import { THROUGHPUT_SAMPLE_MS } from './peer-set/throughput'

export type TURNContentDemand = ReturnType<LaneSet['schedulingDemand']>

const LARGE_TRANSFER_BYTES = 4 * 1024 * 1024
const WARMUP_MS = 2000
const STALL_MS = 3000
const RATE_WINDOW_MS = 5000
const SLOW_BYTES_PER_SECOND = 1024 * 1024

interface Sample { at: number; useful: number }
interface Pressure { started: number; progress: number; latest: Sample; samples: Sample[] }

export interface TURNNeed {
  discovery: TURNMode | undefined
  recovery: TURNMode | undefined
  networkWork: boolean
}

export function canRecover(need: TURNNeed, role: TURNGrant['role']): boolean {
  return need.recovery === 'all' || (need.recovery === 'parallel' && role === 'parallel')
}

export class TURNDeliveryPressure {
  #tail: { since: number; unfinished: number; useful: number } | undefined

  evaluate(now: number, demand: TURNContentDemand): TURNNeed {
    const discovery = this.observe(now, demand)
    const { queuedBytes, capacityWaitingBytes, networkWaitingBytes, unfinishedBytes, usefulBytes } = demand
    const networkWork = unfinishedBytes > 0 || networkWaitingBytes > 0 || queuedBytes > capacityWaitingBytes
    const need = { discovery, recovery: discovery, networkWork }
    if (queuedBytes > capacityWaitingBytes + networkWaitingBytes) {
      need.recovery = 'all'
    } else if (networkWaitingBytes > 0) {
      need.recovery ??= 'parallel'
    } else if (unfinishedBytes > 0 && capacityWaitingBytes === 0 && demand.remainingBytes <= demand.inFlightBytes) {
      // Tail fragments can still advance between whole-block completions.
      const previous = this.#tail
      const progress = !previous || unfinishedBytes < previous.unfinished || usefulBytes > previous.useful
      const since = progress ? now : previous.since
      this.#tail = { since, unfinished: unfinishedBytes, useful: usefulBytes }
      if (now - since >= STALL_MS) need.recovery = 'all'
      return need
    }
    this.#tail = undefined
    return need
  }

  #pressure: Pressure | undefined

  observe(now: number, demand: TURNContentDemand): TURNMode | undefined {
    const fullWindow = demand.queuedBytes === 0 && demand.inFlightBytes > 0 &&
      demand.remainingBytes > demand.inFlightBytes && demand.capacityWaitingBytes === 0
    if (!fullWindow && demand.networkWaitingBytes === 0) {
      this.#pressure = undefined
      return
    }

    const sample = { at: now, useful: demand.usefulBytes }
    const pressure = this.#pressure ??= { started: now, progress: now, latest: sample, samples: [sample] }
    if (now > pressure.latest.at) {
      if (sample.useful > pressure.latest.useful) pressure.progress = now
      pressure.latest = sample
      // Useful bytes arrive in complete blocks. Keep one observation per sampling interval
      // and the closest baseline at or before the cutoff, including across delayed ticks.
      const samples = pressure.samples
      if (now - samples.at(-1)!.at >= THROUGHPUT_SAMPLE_MS) samples.push(sample)
      while (samples.length > 1 && samples[1]!.at <= now - RATE_WINDOW_MS) samples.shift()
    }
    const latest = pressure.latest
    if (demand.remainingBytes <= LARGE_TRANSFER_BYTES && latest.at - pressure.started <= WARMUP_MS) return
    const baseline = pressure.samples[0]!
    const elapsed = latest.at - baseline.at
    const undersupplied = elapsed >= RATE_WINDOW_MS &&
      Math.max(0, latest.useful - baseline.useful) * 1000 < SLOW_BYTES_PER_SECOND * elapsed
    return latest.at - pressure.progress >= STALL_MS || undersupplied ? 'all' : 'parallel'
  }

  reset(): void {
    this.#pressure = undefined
    this.#tail = undefined
  }
}
