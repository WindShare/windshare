import { EVIDENCE_LIFETIME_MILLISECONDS, MINIMUM_SAMPLE_MILLISECONDS, type DeliverySample, type ResponseSample } from './completion'

const SAMPLE_WINDOW_MILLISECONDS = 250
const SAMPLE_WEIGHT = 0.25
// Require half a fragment of timed payload across bursts. A single
// framing-sized tail is too sensitive to callback scheduling.
const MINIMUM_FRAGMENT_FRACTION = 0.5
type TimedResponse = ResponseSample & { readonly started: number; readonly at: number }

/** One physical lane shares a service clock, even when responses interleave. */
export class DeliverySamples {
  #baseReceipt: ResponseSample | undefined
  #recentDelay = 0
  #firstReceipt: ResponseSample | undefined
  #run: { creditBytes: number; creditStep: number; spacingMilliseconds: number; extraMilliseconds: number } | undefined
  #lastPair: { at: number; millisecondsPerByte: number } | undefined
  #largest: TimedResponse | undefined
  #latest: TimedResponse | undefined
  #bytesSinceReply = 0
  #lastReceipt: number | undefined
  #lastService: number | undefined
  #rate = 0
  #since = 0
  #bytes = 0
  #minimumBytes = 0
  #tails: { since: number; bytes: number; rate: number; target: number } | undefined

  get #lifetime(): number { return Math.max(EVIDENCE_LIFETIME_MILLISECONDS, 2 * this.baseDelay) }

  sample(now: number): DeliverySample {
    if (this.#lastReceipt === undefined) return { kind: 'unknown' }
    const stale = now - this.#lastReceipt > this.#lifetime
    // Once both expire, revalidate against the last measured rate. A newer
    // tiny reply only takes precedence while it still carries fresh evidence.
    if (this.#lastService === undefined || (!stale && now - this.#lastService > this.#lifetime)) {
      const overlap = !stale && this.#run && this.#latest && now - this.#latest.at <= this.#lifetime
        ? { baseMilliseconds: this.baseDelay, extraMilliseconds: this.#run.extraMilliseconds, bytes: this.#latest.bytes } : undefined
      const pair = this.#frontierPair(now)
      const response = this.#response(now)
      const sample = {
        response, firstReceiptMilliseconds: this.#recentDelay, overlap,
        // Ordinary ranking keeps the smoothed delay. An incomplete reply
        // also needs its observed startup for a frontier comparison.
        ...(!response && this.#firstReceipt && { incompleteStartupMilliseconds: this.#firstReceipt.milliseconds }),
        ...(pair ? { replyMillisecondsPerByte: pair.millisecondsPerByte } : {}),
      }
      const tails = this.#tails
      if (!stale && tails && now - tails.since <= this.#lifetime) {
        return { kind: 'response', ...sample, partial: {
          bytesPerSecond: tails.rate, firstReceiptMilliseconds: this.baseDelay,
          fraction: tails.bytes / tails.target,
        } }
      }
      return { kind: stale ? 'stale-response' : 'response', ...sample }
    }
    return { kind: stale ? 'stale-service' : 'service', bytesPerSecond: this.#rate, firstReceiptMilliseconds: this.baseDelay }
  }

  #frontierPair(now: number) {
    const pair = this.#lastPair
    if (!pair || now - pair.at <= this.#lifetime) return pair
    // Expiry must not make a slow idle path cheaper while a frontier waits
    // for credit. Only the final timed reply can price a stale revalidation.
    if (this.#run && pair.at === this.#lastReceipt) return pair
    return undefined
  }

  #response(now: number): ResponseSample | undefined {
    if (this.#largest && now - this.#largest.at <= this.#lifetime) return this.#largest
    if (this.#latest && (this.#latest.at === this.#lastReceipt || now - this.#latest.at <= this.#lifetime)) return this.#latest
    return undefined
  }

  delivered(now: number, started: number, firstReceiptAt: number, bytes: number): void {
    const milliseconds = Math.max(MINIMUM_SAMPLE_MILLISECONDS, now - started)
    if (this.#latest && started < this.#latest.at && now - this.#latest.at <= this.#lifetime) {
      const creditStep = Math.min(bytes, this.#latest.bytes)
      this.#run = {
        creditBytes: (this.#run?.creditBytes ?? 0) + creditStep, creditStep,
        spacingMilliseconds: now - this.#latest.at,
        extraMilliseconds: Math.max(MINIMUM_SAMPLE_MILLISECONDS, milliseconds - this.#latest.milliseconds),
      }
      // The entire reply must fall inside the interval and account for
      // all its payload. A third response can interleave without finishing.
      const { spacingMilliseconds } = this.#run
      this.#lastPair = firstReceiptAt > this.#latest.at && this.#bytesSinceReply === bytes &&
        started >= this.#latest.started && milliseconds > this.#latest.milliseconds && spacingMilliseconds >= MINIMUM_SAMPLE_MILLISECONDS
        ? { at: now, millisecondsPerByte: spacingMilliseconds / bytes }
        : undefined
    } else {
      // An isolated reply ends overlap credit without erasing or refreshing
      // the last pair's independently timed evidence.
      this.#run = undefined
    }
    // Smaller responses cannot erase or renew the largest recent complete
    // observation. Coalesced bursts still have a measurable end-to-end cost.
    this.#bytesSinceReply = 0
    this.#latest = { bytes, milliseconds, started, at: now }
    if (!this.#largest || bytes >= this.#largest.bytes || now - this.#largest.at > this.#lifetime) this.#largest = this.#latest
  }

  get firstReceipt(): ResponseSample | undefined { return this.#firstReceipt }
  get hasDeliveredReply(): boolean { return this.#latest !== undefined }
  get run() { return this.#run }
  get baseDelay(): number { return this.#baseReceipt?.milliseconds ?? 0 }
  get startupDelay(): number {
    const base = this.#baseReceipt
    // Subtract serialization from the same receipt that set the minimum.
    // A later tiny reply must not change the cost of that fragment.
    return base && this.#rate > 0 ? Math.max(0, base.milliseconds - base.bytes * 1000 / this.#rate) : 0
  }
  get serviceRate(): number | undefined { return this.#lastService === undefined ? undefined : this.#rate }

  get lastReceiptAt(): number | undefined { return this.#lastReceipt }

  expireService(): void { this.#lastService = undefined }

  first(now: number, started: number, bytes: number, receiving: boolean): void {
    const delay = Math.max(MINIMUM_SAMPLE_MILLISECONDS, now - started)
    // The minimum avoids counting contention as pipeline capacity. Until
    // service is measurable, price replies at their recent observed latency.
    this.#firstReceipt = { bytes, milliseconds: delay }
    if (!this.#baseReceipt || delay < this.#baseReceipt.milliseconds) this.#baseReceipt = this.#firstReceipt
    this.#recentDelay = this.#recentDelay === 0 ? delay : this.#recentDelay + SAMPLE_WEIGHT * (delay - this.#recentDelay)
    if (this.#lastService !== undefined && now - this.#lastService > this.#lifetime) {
      this.#lastService = undefined
    }
    if (!receiving || this.#lastReceipt === undefined) {
      this.#since = now
      this.#bytes = 0
      this.#minimumBytes = Math.floor(bytes * MINIMUM_FRAGMENT_FRACTION)
    }
    this.#recordReceipt(now, bytes)
  }

  #recordReceipt(now: number, bytes: number): void {
    this.#lastReceipt = now
    this.#bytesSinceReply += bytes
  }

  continuation(now: number, bytes: number, endOfBurst: boolean): void {
    this.#recordReceipt(now, bytes)
    this.#bytes += bytes
    const elapsed = now - this.#since
    // Coalesced callbacks have no measurable service interval. Carry their
    // bytes forward until the clock actually advances.
    if (elapsed < MINIMUM_SAMPLE_MILLISECONDS) return
    let observed = this.#bytes * 1000 / elapsed
    if (this.#bytes < this.#minimumBytes) {
      // Only fold a finished interval once. Each new burst starts its
      // own clock after first receipt, excluding idle gaps and latency.
      if (!endOfBurst) return
      if (!this.#tails || now - this.#tails.since > this.#lifetime) {
        this.#tails = { since: now, bytes: 0, rate: 0, target: this.#minimumBytes }
      }
      // A delayed framing-sized tail must not dominate the next burst.
      this.#tails.bytes += this.#bytes
      this.#tails.rate += (observed - this.#tails.rate) * this.#bytes / this.#tails.bytes
      if (this.#tails.bytes < this.#tails.target) return
      observed = this.#tails.rate
    }
    this.#tails = undefined
    this.#rate = this.#lastService === undefined || now - this.#lastService > this.#lifetime || observed < this.#rate
      ? observed : this.#rate + SAMPLE_WEIGHT * (observed - this.#rate)
    this.#lastService = now
    if (elapsed >= SAMPLE_WINDOW_MILLISECONDS) {
      this.#since = now
      this.#bytes = 0
    }
  }
}
