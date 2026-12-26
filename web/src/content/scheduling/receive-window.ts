import { DeliverySamples } from './delivery-samples'
import {
  estimateCompletion, estimateForRanking, estimateQueueMilliseconds, estimateRemaining, estimateUnqueued, isStale,
  type DeliveryEstimate, type DeliveryLoad, type DeliveryProgress,
} from './completion'

export interface BlockReceiveAdmission {
  readonly waitedMilliseconds: number
  readonly unfinishedBytes: number
  readonly aheadBytes: number
  readonly bytesPerSecond: number
  readonly firstReceiptMilliseconds: number
  readonly unqueuedMilliseconds: number
  readonly queueMilliseconds: number
  readonly rankingMilliseconds: number
}

export interface BlockReceivePermit {
  readonly admission: BlockReceiveAdmission
  progress(): DeliveryProgress
  receive(objectBytes: number): void
  complete(): void
  close(): void
}

interface IncomingResponse {
  readonly started: number
  readonly totalBytes: number
  readonly reservedMilliseconds: number
  remaining: number
  first: boolean
  completed: boolean
  closed: boolean
  lastReceiptAt: number | undefined
}

function reservedTime(response: IncomingResponse): number {
  return response.reservedMilliseconds * response.remaining / response.totalBytes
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
  #active = 0
  #receiving = 0
  #remainingBytes = 0

  constructor(now: () => number = () => performance.now()) {
    this.#now = now
  }

  get available(): boolean {
    const ahead = this.#samples.aheadBytes(this.#receiving > 0)
    // Cold lanes need one real request, but waiting descriptors must remain in
    // the receiver's allocation queue so a later frontier can overtake them.
    return this.#active === 0 || (ahead > 0 && this.#remainingBytes <= ahead)
  }

  get unfinishedBytes(): number { return this.#remainingBytes }

  load(now = this.#now()): DeliveryLoad {
    return this.#loadBefore(now)
  }

  #loadBefore(now: number, stop?: IncomingResponse): DeliveryLoad {
    const sample = this.#samples.sample(now)
    if (!stop && 'bytesPerSecond' in sample) return { remainingBytes: this.#remainingBytes, reservedMilliseconds: 0, sample }
    let remainingBytes = 0, reservedMilliseconds = 0
    // Later admissions cannot move an existing request's predicted finish.
    for (const response of this.#responses) {
      if (response === stop) break
      remainingBytes += response.remaining
      if (!('bytesPerSecond' in sample)) reservedMilliseconds += reservedTime(response)
    }
    return { remainingBytes, reservedMilliseconds, sample }
  }

  estimateCompletion(bytes: number): DeliveryEstimate { return estimateCompletion(this.load(), bytes) }
  estimateQueueMilliseconds(): number { return estimateQueueMilliseconds(this.load()) }

  #progress(response: IncomingResponse): DeliveryProgress {
    const now = this.#now()
    const elapsedMilliseconds = Math.max(0, now - response.started)
    const load = this.#loadBefore(now, response)
    const { sample } = load
    let delay = reservedTime(response)
    if ('bytesPerSecond' in sample) delay = response.first ? sample.firstReceiptMilliseconds : 0
    if (response.first) delay = Math.max(0, delay - elapsedMilliseconds)
    return {
      remainingBytes: response.remaining, awaitingFirstReceipt: response.first,
      completed: response.completed || response.closed, elapsedMilliseconds,
      silentMilliseconds: Math.max(0, now - (response.lastReceiptAt ?? response.started)),
      remaining: estimateRemaining(load, response.remaining, delay),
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
      totalBytes: bytes, reservedMilliseconds: estimateUnqueued(sample, bytes),
      started, remaining: bytes, first: true, completed: false, closed: false, lastReceiptAt: undefined,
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
      if (response.first || !this.#samples.hasReceipt) {
        this.#samples.first(now, response.started, received, this.#receiving > 0)
        response.first = false
      } else {
        this.#samples.continuation(now, received, response.remaining === 0 && this.#receiving === 1)
      }
      if (response.remaining > 0 && !receiving) { receiving = true; this.#receiving += 1 }
      if (response.remaining === 0) {
        this.#samples.delivered(now, started, bytes)
        if (receiving) { receiving = false; this.#receiving -= 1 }
      }
      if (!wasAvailable && this.available) this.#notifyAvailable()
    }
    return {
      admission: Object.freeze({
        waitedMilliseconds: started - queuedAt, unfinishedBytes: this.#remainingBytes,
        aheadBytes: this.#samples.aheadBytes(this.#receiving > 0), bytesPerSecond: 'bytesPerSecond' in sample ? sample.bytesPerSecond : 0,
        firstReceiptMilliseconds: sample.kind === 'unknown' ? 0 : sample.firstReceiptMilliseconds,
        unqueuedMilliseconds: response.reservedMilliseconds,
        queueMilliseconds: estimateQueueMilliseconds(load),
        rankingMilliseconds: estimateForRanking(load, bytes).milliseconds,
      }),
      progress: () => this.#progress(response),
      receive,
      complete: () => {
        if (response.closed || response.completed) return
        // A lane without receipt callbacks can still establish response latency.
        // Settlement after a partial callback is not another wire fragment.
        if (response.first) receive(response.remaining)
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
      close: () => {
        if (response.closed) return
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
