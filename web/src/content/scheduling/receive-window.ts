import { FRAGMENT_PAYLOAD_BYTES } from '../flow'
import { DeliverySamples } from './delivery-samples'
import type { SamplingOutcome } from './sampling'
import {
  estimateCompletion, estimateForRanking, estimateQueueMilliseconds, finishAfter, isStale, MINIMUM_SAMPLE_MILLISECONDS,
  queuedEstimate, requestCost, trialEstimate,
  type DeliveryCost, type DeliveryEstimate, type DeliveryLoad, type DeliveryProgress,
} from './completion'

export interface RescueCandidate {
  readonly reservation: DeliveryEstimate
  readonly forecast: DeliveryEstimate
  readonly unfinishedBytes: number
}

export interface BlockReceiveAdmission {
  readonly waitedMilliseconds: number
  readonly unfinishedBytes: number
  readonly aheadBytes: number
  readonly bytesPerSecond: number
  readonly firstReceiptMilliseconds: number
  readonly responseSampleBytes: number
  readonly overlapMilliseconds: number
  readonly unqueuedMilliseconds: number
  readonly queueMilliseconds: number
  readonly rankingMilliseconds: number
}

export interface BlockReceivePermit {
  readonly admission: BlockReceiveAdmission
  progress(): DeliveryProgress
  receive(objectBytes: number): void
  complete(): void
  close(outcome?: SamplingOutcome): void
}

interface IncomingResponse {
  readonly started: number
  readonly totalBytes: number
  readonly reserved: DeliveryCost
  remaining: number
  firstReceiptAt: number | undefined
  completed: boolean
  closed: boolean
  lastReceiptAt: number | undefined
}

function remainingCost(response: IncomingResponse, now: number): DeliveryCost {
  const { startupMilliseconds, workMilliseconds } = response.reserved
  return {
    startupMilliseconds: response.firstReceiptAt === undefined ? Math.max(0, startupMilliseconds - Math.max(0, now - response.started)) : 0,
    workMilliseconds: workMilliseconds * response.remaining / response.totalBytes,
  }
}

// The prefix includes startup. Silence must weaken it even before expiry.
function livePrefixPace(response: IncomingResponse, now: number): number | undefined {
  if (response.lastReceiptAt === undefined || response.remaining === 0) return
  const elapsed = response.lastReceiptAt - response.started
  if (elapsed < MINIMUM_SAMPLE_MILLISECONDS) return
  return Math.max(elapsed, now - response.lastReceiptAt) / (response.totalBytes - response.remaining)
}

const RECEIVE_AHEAD_MILLISECONDS = 250

// Between streams only startup can overlap the next response. Counting the
// first fragment's transmission twice would pin work behind a narrow link.
function receiveAheadBytes(samples: DeliverySamples, streaming: boolean): number {
  if (samples.serviceRate !== undefined) {
    const slack = streaming ? RECEIVE_AHEAD_MILLISECONDS : Math.min(samples.startupDelay, RECEIVE_AHEAD_MILLISECONDS)
    return samples.serviceRate * (samples.baseDelay + slack) / 1000
  }
  const first = samples.firstReceipt
  if (!first) return 0
  // The first prefix includes startup. Until a response finishes or a
  // continuation measures service, it cannot justify two overlapping windows.
  if (!samples.hasDeliveredReply) {
    return first.bytes * Math.max(samples.baseDelay, RECEIVE_AHEAD_MILLISECONDS) / first.milliseconds
  }
  const credit = first.bytes * (samples.baseDelay + RECEIVE_AHEAD_MILLISECONDS) / first.milliseconds
  const run = samples.run
  if (!run) return credit
  // Growth is bounded by successful replies and one response delay of
  // traffic. Slower spacing immediately contracts the extra credit.
  const pipeline = run.creditStep * samples.baseDelay / Math.max(MINIMUM_SAMPLE_MILLISECONDS, run.spacingMilliseconds)
  return Math.max(credit, Math.min(run.creditBytes, pipeline))
}

/**
 * A physical lane needs enough unfinished data to hide response latency, not a
 * fixed number of large competing records. Receipt replenishes the pipeline
 * before authentication/output completion, so fast or distant peers stay busy.
 */
export class BlockReceiveWindow {
  readonly #now: () => number
  readonly #listeners = new Set<() => void>()
  readonly #responses = new Set<IncomingResponse>()
  #samples = new DeliverySamples()
  #probeCooldownStart: number | undefined
  #active = 0
  #receiving = 0
  #remainingBytes = 0

  constructor(now: () => number = () => performance.now()) {
    this.#now = now
  }

  get available(): boolean {
    const ahead = receiveAheadBytes(this.#samples, this.#receiving > 0)
    // Cold lanes need one real request, but waiting descriptors must remain in
    // the receiver's allocation queue so a later frontier can overtake them.
    return this.#active === 0 || (ahead > 0 && this.#remainingBytes <= ahead)
  }

  get unfinishedBytes(): number { return this.#remainingBytes }
  get probeCooldownStart(): number | undefined { return this.#probeCooldownStart }

  load(now = this.#now()): DeliveryLoad {
    return this.#loadBefore(now)
  }

  #loadBefore(now: number, stop?: IncomingResponse): DeliveryLoad {
    const sample = this.#samples.sample(now)
    if (!stop && 'bytesPerSecond' in sample) return { remainingBytes: this.#remainingBytes, reservedMilliseconds: 0, sample }
    let remainingBytes = 0, reservedMilliseconds = 0
    let prefixMillisecondsPerByte: number | undefined
    let pendingStreamStarted: number | undefined
    // Later admissions cannot move an existing request's predicted finish.
    for (const response of this.#responses) {
      if (response === stop) break
      remainingBytes += response.remaining
      if (response.remaining > 0 && response.totalBytes > FRAGMENT_PAYLOAD_BYTES) pendingStreamStarted ??= response.started
      if (!('bytesPerSecond' in sample)) reservedMilliseconds = finishAfter(reservedMilliseconds, remainingCost(response, now))
      prefixMillisecondsPerByte ??= livePrefixPace(response, now)
    }
    return {
      remainingBytes, reservedMilliseconds, sample, ...(prefixMillisecondsPerByte && { prefixMillisecondsPerByte }),
      ...(pendingStreamStarted !== undefined && { pendingStreamStarted }),
    }
  }

  estimateCompletion(bytes: number): DeliveryEstimate { return estimateCompletion(this.load(), bytes) }
  rescueCandidate(bytes: number): RescueCandidate {
    const load = this.load()
    const reservation = estimateCompletion(load, bytes)
    const trial = trialEstimate(load, bytes)
    // Optimism can justify sampling new content, never racing existing bytes.
    return { reservation, forecast: trial.milliseconds > reservation.milliseconds ? trial : reservation,
      unfinishedBytes: load.remainingBytes }
  }

  estimateQueueMilliseconds(): number { return estimateQueueMilliseconds(this.load()) }

  #progress(response: IncomingResponse): DeliveryProgress {
    const now = this.#now()
    const elapsedMilliseconds = Math.max(0, now - response.started)
    const load = this.#loadBefore(now, response)
    const { sample } = load
    let cost: DeliveryCost
    if ('bytesPerSecond' in sample) {
      const remaining = requestCost(sample, response.remaining)
      cost = { ...remaining, startupMilliseconds: response.firstReceiptAt === undefined
        ? Math.max(0, remaining.startupMilliseconds - elapsedMilliseconds) : 0 }
    } else {
      cost = remainingCost(response, now)
      // Arrival counts down before first receipt. Later requests still
      // reserve the serial work until actual bytes retire it.
      if (response.firstReceiptAt === undefined) {
        const elapsedWork = Math.max(0, elapsedMilliseconds - response.reserved.startupMilliseconds)
        cost = { ...cost, workMilliseconds: Math.max(0, cost.workMilliseconds - elapsedWork) }
      }
    }
    return {
      remainingBytes: response.remaining,
      unansweredMilliseconds: response.firstReceiptAt === undefined
        ? Math.max(0, now - Math.max(response.started, this.#samples.lastReceiptAt ?? response.started)) : 0,
      completed: response.completed || response.closed, elapsedMilliseconds,
      silentMilliseconds: Math.max(0, now - (response.lastReceiptAt ?? response.started)),
      remaining: queuedEstimate(load, cost),
    }
  }

  tryAcquire(bytes: number, queuedAt = this.#now()): BlockReceivePermit | undefined {
    if (!Number.isSafeInteger(bytes) || bytes <= 0) throw new RangeError('Block admission requires positive bytes')
    if (!this.available) return undefined
    return this.#begin(bytes, queuedAt)
  }

  /** A waiter drains available capacity; only a blocked-to-ready edge needs a new turn. */
  subscribeAvailable(listener: () => void): () => void {
    this.#listeners.add(listener)
    return () => { this.#listeners.delete(listener) }
  }

  #notifyAvailable(): void {
    for (const listener of this.#listeners) listener()
  }

  #begin(bytes: number, queuedAt: number): BlockReceivePermit {
    const started = this.#now()
    // Even an active lane may have gone silent. Old evidence can admit one
    // revalidation, but cannot refill a pipeline before receipt confirms supply.
    const load = this.load(started)
    const { sample } = load
    if (isStale(sample.kind)) this.#samples = new DeliverySamples()
    else if (sample.kind === 'response') this.#samples.expireService()
    this.#active += 1
    this.#remainingBytes += bytes
    const response: IncomingResponse = {
      totalBytes: bytes, reserved: requestCost(sample, bytes),
      started, remaining: bytes, firstReceiptAt: undefined, completed: false, closed: false, lastReceiptAt: undefined,
    }
    this.#responses.add(response)
    let receiving = false
    const receive = (objectBytes: number) => {
      if (response.closed || response.completed || !Number.isSafeInteger(objectBytes) || objectBytes <= 0) return
      const now = this.#now()
      // Trailing record framing can arrive after the plaintext budget reaches
      // zero; refresh attempt liveness without feeding tiny overhead tails into
      // the throughput estimator.
      response.lastReceiptAt = now
      const received = Math.min(response.remaining, objectBytes)
      if (received === 0) return
      const wasAvailable = this.available
      response.remaining -= received
      this.#remainingBytes -= received
      if (response.firstReceiptAt === undefined || this.#samples.lastReceiptAt === undefined) {
        this.#samples.first(now, response.started, received, this.#receiving > 0)
        response.firstReceiptAt ??= now
      } else {
        const endOfBurst = response.remaining === 0 && this.#receiving === 1
        this.#samples.continuation(now, received, response.firstReceiptAt - started, endOfBurst)
      }
      if (response.remaining > 0 && !receiving) { receiving = true; this.#receiving += 1 }
      if (response.remaining === 0) {
        this.#samples.delivered(now, started, response.firstReceiptAt, bytes)
        if (receiving) { receiving = false; this.#receiving -= 1 }
      }
      if (!wasAvailable && this.available) this.#notifyAvailable()
    }
    return {
      admission: Object.freeze({
        waitedMilliseconds: started - queuedAt, unfinishedBytes: this.#remainingBytes,
        aheadBytes: receiveAheadBytes(this.#samples, this.#receiving > 0), bytesPerSecond: 'bytesPerSecond' in sample ? sample.bytesPerSecond : 0,
        firstReceiptMilliseconds: sample.kind === 'unknown' ? 0 : sample.firstReceiptMilliseconds,
        responseSampleBytes: 'response' in sample ? sample.response?.bytes ?? 0 : 0,
        overlapMilliseconds: response.reserved.startupMilliseconds,
        unqueuedMilliseconds: finishAfter(0, response.reserved),
        queueMilliseconds: estimateQueueMilliseconds(load),
        rankingMilliseconds: estimateForRanking(load, bytes).milliseconds,
      }),
      progress: () => this.#progress(response),
      receive,
      complete: () => {
        if (response.closed || response.completed) return
        // A lane without receipt callbacks can still establish response latency.
        // Settlement after a partial callback is not another wire fragment.
        if (response.firstReceiptAt === undefined) receive(response.remaining)
        else if (response.remaining > 0) {
          const wasAvailable = this.available
          response.lastReceiptAt = this.#now()
          this.#remainingBytes -= response.remaining
          response.remaining = 0
          receiving = false
          this.#receiving--
          if (!wasAvailable && this.available) this.#notifyAvailable()
        }
        response.completed = true
      },
      close: outcome => {
        if (response.closed) return
        // A race lost before first receipt never sampled delivery. A late
        // settlement must not undo the cooldown of a newer attempt.
        if (outcome !== undefined && (outcome !== 'superseded' || response.firstReceiptAt !== undefined)) {
          this.#probeCooldownStart = Math.max(started, this.#probeCooldownStart ?? -Infinity)
        }
        const wasAvailable = this.available
        response.closed = true
        this.#active -= 1
        if (receiving) this.#receiving -= 1
        this.#remainingBytes -= response.remaining
        this.#responses.delete(response)
        if (!wasAvailable && this.available) this.#notifyAvailable()
      },
    }
  }
}
