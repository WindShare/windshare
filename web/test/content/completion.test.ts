import { describe, expect, it } from 'vitest'
import {
  estimateCompletion, estimateQueueMilliseconds, fitsConsumptionWindow, INITIAL_BLOCK_MILLISECONDS,
  type DeliveryEstimate, type DeliveryLoad,
} from '../../src/content/scheduling/completion'
import { fitsReadAhead } from '../../src/content/scheduling/frontier'

// Browser forecasts can evolve with local output constraints without changing
// the native receiver or an interoperability fixture.
describe('browser delivery forecasts', () => {
  function service(bytesPerSecond: number, latency: number, kind: 'service' | 'stale-service' = 'service') {
    return { kind, bytesPerSecond, startupMilliseconds: latency, minimumReceiptMilliseconds: latency, firstReceiptMilliseconds: latency }
  }

  const block = 1000
  const maximumEstimateMs = 60 * 60 * 1000
  const cases: {
    name: string; load: DeliveryLoad; bytes: number; queueMs: number; expected: DeliveryEstimate
  }[] = [
    {
      name: 'cold idle lanes have no measured capacity',
      load: { remainingBytes: 0, reservedMilliseconds: 0, sample: { kind: 'unknown' } },
      bytes: block, queueMs: 0, expected: { evidence: 'unknown', milliseconds: INITIAL_BLOCK_MILLISECONDS },
    },
    {
      name: 'cold queues count outstanding responses',
      load: { remainingBytes: 5000, reservedMilliseconds: 2 * INITIAL_BLOCK_MILLISECONDS, sample: { kind: 'unknown' } },
      bytes: block, queueMs: 2 * INITIAL_BLOCK_MILLISECONDS,
      expected: { evidence: 'unknown', milliseconds: 3 * INITIAL_BLOCK_MILLISECONDS },
    },
    {
      name: 'receipt reduces remaining network work',
      load: { remainingBytes: block, reservedMilliseconds: 0,
        sample: service(5000, 100) },
      bytes: block, queueMs: 200, expected: { evidence: 'service', milliseconds: 400 },
    },
    {
      name: 'response startup overlaps a short queue',
      load: { remainingBytes: block, reservedMilliseconds: 0,
        sample: service(10000, 200) },
      bytes: block, queueMs: 100, expected: { evidence: 'service', milliseconds: 300 },
    },
    {
      name: 'queued transmission hides response startup',
      load: { remainingBytes: 5000, reservedMilliseconds: 0,
        sample: service(10000, 200) },
      bytes: block, queueMs: 500, expected: { evidence: 'service', milliseconds: 600 },
    },
    {
      name: 'authentication does not occupy the network queue',
      load: { remainingBytes: 0, reservedMilliseconds: 0,
        sample: service(10000, 200) },
      bytes: block, queueMs: 0, expected: { evidence: 'service', milliseconds: 300 },
    },
    {
      name: 'stale evidence remains explicit',
      load: { remainingBytes: 0, reservedMilliseconds: 0,
        sample: service(1000, 0, 'stale-service') },
      bytes: block, queueMs: 0, expected: { evidence: 'stale-service', milliseconds: 1000 },
    },
    {
      name: 'very slow forecasts remain bounded',
      load: { remainingBytes: 1024 * 1024, reservedMilliseconds: 0,
        sample: service(1e-6, 0) },
      bytes: 1, queueMs: maximumEstimateMs, expected: { evidence: 'service', milliseconds: maximumEstimateMs },
    },
  ]
  it.each(cases)('$name', ({ load, bytes, queueMs, expected }) => {
    expect(estimateCompletion(load, bytes)).toEqual(expected)
    expect(estimateQueueMilliseconds(load)).toBe(queueMs)
  })

  it('gives a spare block only the remaining range time on a measured stream', () => {
    const stream = { remainingBytes: block, reservedMilliseconds: 0, sample: service(4000, 0) }
    const spare = { remainingBytes: 0, reservedMilliseconds: 0, sample: service(1600, 0) }
    const demand = { position: 'read-ahead' as const, bytes: block, distance: 4n, followingBytes: 0 }
    const aggregateRate = stream.sample.bytesPerSecond + spare.sample.bytesPerSecond
    // The spare needs 625 ms. At 4000 B/s the queue and block take 500 ms,
    // so another 500 bytes of useful work make parallel delivery break even.
    expect(fitsReadAhead(stream, spare, { ...demand, followingBytes: 499 }, aggregateRate)).toBe(false)
    expect(fitsReadAhead(stream, spare, { ...demand, followingBytes: 500 }, aggregateRate)).toBe(true)
    const stale = { ...stream, sample: service(4000, 0, 'stale-service') }
    expect(fitsReadAhead(stale, spare, demand, spare.sample.bytesPerSecond)).toBe(true)
  })
})

describe('browser read-ahead consumption window', () => {
  const block = 1000, aggregateRate = 5000
  const cases: { name: string; estimate: DeliveryEstimate; distance: bigint; fits: boolean }[] = [
    { name: 'frontiers have no read-ahead slack', estimate: { evidence: 'service', milliseconds: 100 }, distance: 0n, fits: false },
    { name: 'independent capacity finishes before consumption', estimate: { evidence: 'service', milliseconds: 500 }, distance: 4n, fits: true },
    { name: 'slow spare lanes would create the next output hole', estimate: { evidence: 'service', milliseconds: 500 }, distance: 1n, fits: false },
    { name: 'bootstrap is not proven capacity', estimate: { evidence: 'unknown', milliseconds: INITIAL_BLOCK_MILLISECONDS }, distance: 4n, fits: false },
    { name: 'latency cannot supply read-ahead', estimate: { evidence: 'response', milliseconds: 10 }, distance: 4n, fits: false },
    { name: 'stale capacity cannot fill read-ahead', estimate: { evidence: 'stale-service', milliseconds: 100 }, distance: 4n, fits: false },
  ]
  it.each(cases)('$name', ({ estimate, distance, fits }) => {
    expect(fitsConsumptionWindow(estimate, block, distance, aggregateRate)).toBe(fits)
  })
})
