import { EVIDENCE_LIFETIME_MILLISECONDS, MINIMUM_SAMPLE_MILLISECONDS, type DeliverySample } from './completion'

const RECEIVE_AHEAD_MILLISECONDS = 250
const SAMPLE_WINDOW_MILLISECONDS = 250
const SAMPLE_WEIGHT = 0.25

/** One physical lane shares a service clock, even when responses interleave. */
export class DeliverySamples {
  #baseDelay = 0
  #response = 0
  #firstCredit = 0
  #largestFirst = 0
  #largestAt = 0
  #lastReceipt: number | undefined
  #lastService: number | undefined
  #rate = 0
  #since = 0
  #bytes = 0

  get #lifetime(): number { return Math.max(EVIDENCE_LIFETIME_MILLISECONDS, 2 * this.#baseDelay) }

  sample(now: number): DeliverySample {
    if (this.#lastReceipt === undefined) return { kind: 'unknown' }
    const stale = now - this.#lastReceipt > this.#lifetime
    // A run of tiny files can keep the path alive without confirming its old rate.
    if (this.#lastService === undefined || (this.#lastReceipt !== this.#lastService && now - this.#lastService > this.#lifetime)) {
      const observedBytes = this.#largestAt === this.#lastReceipt || now - this.#largestAt <= this.#lifetime ? this.#largestFirst : 0
      return { kind: stale ? 'stale-latency' : 'latency', observedBytes, startupMilliseconds: this.#response }
    }
    return { kind: stale ? 'stale' : 'recent', bytesPerSecond: this.#rate, startupMilliseconds: this.#baseDelay }
  }

  aheadBytes(streaming: boolean): number {
    // Keep the stream supplied across fragment bursts. Between responses
    // a historical rate alone only justifies one extra interval of slack.
    const slack = streaming ? RECEIVE_AHEAD_MILLISECONDS : Math.min(this.#baseDelay, RECEIVE_AHEAD_MILLISECONDS)
    return this.#lastService === undefined ? this.#firstCredit : this.#rate * (this.#baseDelay + slack) / 1000
  }

  get hasReceipt(): boolean { return this.#lastReceipt !== undefined }

  expireService(): void { this.#lastService = undefined }

  first(now: number, started: number, bytes: number, receiving: boolean): void {
    const delay = Math.max(MINIMUM_SAMPLE_MILLISECONDS, now - started)
    // The minimum avoids counting contention as pipeline capacity. Until
    // service is measurable, price replies at their recent observed latency.
    this.#baseDelay = this.#baseDelay === 0 ? delay : Math.min(this.#baseDelay, delay)
    this.#response = this.#response === 0 ? delay : this.#response + SAMPLE_WEIGHT * (delay - this.#response)
    if (bytes >= this.#largestFirst || now - this.#largestAt > this.#lifetime) {
      this.#largestFirst = bytes
      this.#largestAt = now
    }
    if (this.#lastService !== undefined && now - this.#lastService > this.#lifetime) {
      this.#lastService = undefined
    }
    // First receipt can replenish a bounded window before authentication.
    // Its credit is local to admission and never extrapolated to other sizes.
    this.#firstCredit = bytes * (this.#baseDelay + RECEIVE_AHEAD_MILLISECONDS) / delay
    if (!receiving || !this.hasReceipt) {
      this.#since = now
      this.#bytes = 0
    }
    this.#lastReceipt = now
  }

  continuation(now: number, bytes: number): void {
    this.#lastReceipt = now
    this.#bytes += bytes
    const elapsed = now - this.#since
    // Coalesced callbacks have no measurable service interval. Carry their
    // bytes forward until the clock actually advances.
    if (elapsed < MINIMUM_SAMPLE_MILLISECONDS) return
    const observed = this.#bytes * 1000 / elapsed
    this.#rate = this.#lastService === undefined || now - this.#lastService > this.#lifetime || observed < this.#rate
      ? observed : this.#rate + SAMPLE_WEIGHT * (observed - this.#rate)
    this.#lastService = now
    if (elapsed >= SAMPLE_WINDOW_MILLISECONDS) {
      this.#since = now
      this.#bytes = 0
    }
  }
}
