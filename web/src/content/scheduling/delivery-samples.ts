import { EVIDENCE_LIFETIME_MILLISECONDS, MINIMUM_SAMPLE_MILLISECONDS, type DeliverySample, type ResponseSample } from './completion'

const RECEIVE_AHEAD_MILLISECONDS = 250
const SAMPLE_WINDOW_MILLISECONDS = 250
const SAMPLE_WEIGHT = 0.25
// A short final fragment may be dominated by framing and callback latency.
const MINIMUM_FRAGMENT_FRACTION = 0.5
type TimedResponse = ResponseSample & { readonly at: number }

/** One physical lane shares a service clock, even when responses interleave. */
export class DeliverySamples {
  #baseDelay = 0
  #recentDelay = 0
  #firstCredit = 0
  #largest: TimedResponse | undefined
  #latest: TimedResponse | undefined
  #lastReceipt: number | undefined
  #lastService: number | undefined
  #rate = 0
  #since = 0
  #bytes = 0
  #minimumBytes = 0

  get #lifetime(): number { return Math.max(EVIDENCE_LIFETIME_MILLISECONDS, 2 * this.#baseDelay) }

  sample(now: number): DeliverySample {
    if (this.#lastReceipt === undefined) return { kind: 'unknown' }
    const stale = now - this.#lastReceipt > this.#lifetime
    // A run of tiny files can keep the path alive without confirming its old rate.
    if (this.#lastService === undefined || (this.#lastReceipt !== this.#lastService && now - this.#lastService > this.#lifetime)) {
      return { kind: stale ? 'stale-response' : 'response', response: this.#response(now), firstReceiptMilliseconds: this.#recentDelay }
    }
    return { kind: stale ? 'stale-service' : 'service', bytesPerSecond: this.#rate, firstReceiptMilliseconds: this.#baseDelay }
  }

  #response(now: number): ResponseSample | undefined {
    if (this.#largest && now - this.#largest.at <= this.#lifetime) return this.#largest
    if (this.#latest && (this.#latest.at === this.#lastReceipt || now - this.#latest.at <= this.#lifetime)) return this.#latest
    return undefined
  }

  delivered(now: number, started: number, bytes: number): void {
    // Smaller responses cannot erase or renew the largest recent complete
    // observation. Coalesced bursts still have a measurable end-to-end cost.
    this.#latest = { bytes, milliseconds: Math.max(MINIMUM_SAMPLE_MILLISECONDS, now - started), at: now }
    if (!this.#largest || bytes >= this.#largest.bytes || now - this.#largest.at > this.#lifetime) this.#largest = this.#latest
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
    this.#recentDelay = this.#recentDelay === 0 ? delay : this.#recentDelay + SAMPLE_WEIGHT * (delay - this.#recentDelay)
    if (this.#lastService !== undefined && now - this.#lastService > this.#lifetime) {
      this.#lastService = undefined
    }
    // First receipt can replenish a bounded window before authentication.
    // Its credit is local to admission and never extrapolated to other sizes.
    this.#firstCredit = bytes * (this.#baseDelay + RECEIVE_AHEAD_MILLISECONDS) / delay
    if (!receiving || !this.hasReceipt) {
      this.#since = now
      this.#bytes = 0
      this.#minimumBytes = Math.floor(bytes * MINIMUM_FRAGMENT_FRACTION)
    }
    this.#lastReceipt = now
  }

  continuation(now: number, bytes: number): void {
    this.#lastReceipt = now
    this.#bytes += bytes
    const elapsed = now - this.#since
    // Coalesced callbacks have no measurable service interval. Carry their
    // bytes forward until the clock actually advances.
    if (elapsed < MINIMUM_SAMPLE_MILLISECONDS || this.#bytes < this.#minimumBytes) return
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
