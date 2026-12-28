import { describe, expect, it } from 'vitest'
import { INITIAL_BLOCK_MILLISECONDS, type DeliveryEstimate, type DeliveryProgress } from '../../src/content/scheduling/completion'
import { MINIMUM_RESCUE_MILLISECONDS, rescueDecision, type RescueReason } from '../../src/content/scheduling/exploration'

describe('browser frontier rescue policy', () => {
  const cold: DeliveryEstimate = { evidence: 'unknown', milliseconds: INITIAL_BLOCK_MILLISECONDS }
  const recent = (milliseconds: number): DeliveryEstimate => ({ evidence: 'service', milliseconds })
  const stale = (milliseconds: number): DeliveryEstimate => ({ evidence: 'stale-service', milliseconds })
  it('a slow trial forecast prevents a race but cannot extend a silence timeout', () => {
    const reservation = { evidence: 'response', milliseconds: INITIAL_BLOCK_MILLISECONDS } as const
    const candidate = { reservation, forecast: { ...reservation, milliseconds: 4000 }, unfinishedBytes: 0 }
    const progress = { remainingBytes: 1000, completed: false, elapsedMilliseconds: 600, silentMilliseconds: 0,
      unansweredMilliseconds: 600, remaining: recent(3000) }
    expect(rescueDecision(progress, cold, candidate)).toBeUndefined()
    expect(rescueDecision({ ...progress, silentMilliseconds: 600 }, cold, candidate)).toBe('no-progress')
  })

  const cases: {
    name: string; progress: Omit<DeliveryProgress, 'unansweredMilliseconds'>; initial: DeliveryEstimate
    alternative: DeliveryEstimate; unfinishedBytes?: number; reason?: RescueReason
  }[] = [
    {
      name: 'latency alone cannot beat a moving stream',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 100, silentMilliseconds: 0, remaining: recent(500) },
      initial: recent(600), alternative: { evidence: 'response', milliseconds: 10 },
    },
    {
      name: 'overdue stream is already near completion',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1000, silentMilliseconds: 0, remaining: recent(100) },
      initial: cold, alternative: { evidence: 'response', milliseconds: 10 },
    },
    {
      name: 'steady narrow transfer is past bootstrap with less than half the wait left',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 750, silentMilliseconds: 0, remaining: recent(700) },
      initial: cold, alternative: { evidence: 'response', milliseconds: INITIAL_BLOCK_MILLISECONDS },
    },
    {
      name: 'unmeasured progress cannot spend a trial',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1000, silentMilliseconds: 0,
        remaining: { evidence: 'response', milliseconds: 1000 } },
      initial: cold, alternative: { evidence: 'response', milliseconds: 10 },
    },
    {
      name: 'minimum delay protects transient startup',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: MINIMUM_RESCUE_MILLISECONDS - 1,
        silentMilliseconds: MINIMUM_RESCUE_MILLISECONDS - 1, remaining: cold },
      initial: cold, alternative: recent(1),
    },
    {
      name: 'measured alternatives help before bootstrap expires',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: MINIMUM_RESCUE_MILLISECONDS,
        silentMilliseconds: MINIMUM_RESCUE_MILLISECONDS, remaining: cold },
      initial: cold, alternative: recent(1), reason: 'faster-delivery',
    },
    {
      name: 'ongoing receipt can outlive the initial forecast',
      progress: { remainingBytes: 10, completed: false, elapsedMilliseconds: 10000, silentMilliseconds: 10, remaining: recent(20) },
      initial: recent(100), alternative: recent(100),
    },
    {
      name: 'fully received blocks need no network rescue',
      progress: { remainingBytes: 0, completed: true, elapsedMilliseconds: 5000, silentMilliseconds: 1000, remaining: recent(1) },
      initial: cold, alternative: recent(20),
    },
    {
      name: 'completed delivery never rescues even after carrier retirement',
      progress: { remainingBytes: 0, completed: true, carrierRetired: true, elapsedMilliseconds: 5000, silentMilliseconds: 5000, remaining: recent(1) },
      initial: cold, alternative: recent(20),
    },
    {
      name: 'zero remaining bytes without completion does not trigger faster-delivery',
      progress: { remainingBytes: 0, completed: false, elapsedMilliseconds: 500, silentMilliseconds: 10, remaining: recent(1000) },
      initial: recent(1000), alternative: recent(100),
    },
    {
      name: 'zero remaining bytes without completion waits for the silence threshold',
      progress: { remainingBytes: 0, completed: false, elapsedMilliseconds: 500, silentMilliseconds: 199, remaining: recent(1) },
      initial: recent(200), alternative: recent(50),
    },
    {
      name: 'zero remaining bytes without completion rescues once silent past threshold',
      progress: { remainingBytes: 0, completed: false, elapsedMilliseconds: 500, silentMilliseconds: 200, remaining: recent(1) },
      initial: recent(200), alternative: recent(50), reason: 'no-progress',
    },
    {
      name: 'zero remaining bytes without completion retains unknown-alternative liveness',
      progress: { remainingBytes: 0, completed: false, elapsedMilliseconds: 500, silentMilliseconds: 500, remaining: recent(1) },
      initial: cold, alternative: cold, reason: 'bootstrap-overdue',
    },
    {
      name: 'retired carrier still gives a surviving lane its hedge window',
      progress: { remainingBytes: 0, completed: false, carrierRetired: true, elapsedMilliseconds: 500, silentMilliseconds: 199, remaining: recent(1) },
      initial: recent(5000), alternative: recent(100),
    },
    {
      name: 'retired carrier bounds measured silence by the surviving lane instead of stale forecast',
      progress: { remainingBytes: 0, completed: false, carrierRetired: true, elapsedMilliseconds: 500, silentMilliseconds: 200, remaining: recent(1) },
      initial: recent(5000), alternative: recent(100), reason: 'no-progress',
    },
    {
      name: 'retired carrier still respects cold-start hedge window for unknown alternatives',
      progress: { remainingBytes: 0, completed: false, carrierRetired: true, elapsedMilliseconds: 500, silentMilliseconds: 499, remaining: recent(1) },
      initial: recent(5000), alternative: cold,
    },
    {
      name: 'retired carrier bounds unknown-alternative silence by bootstrap interval instead of stale forecast',
      progress: { remainingBytes: 0, completed: false, carrierRetired: true, elapsedMilliseconds: 500, silentMilliseconds: 500, remaining: recent(1) },
      initial: recent(5000), alternative: cold, reason: 'bootstrap-overdue',
    },
    {
      name: 'silent frontiers do not wait for twice an old forecast',
      progress: { remainingBytes: 131072, completed: false, elapsedMilliseconds: 8824, silentMilliseconds: 8824, remaining: stale(250) },
      initial: recent(5056), alternative: recent(439), reason: 'no-progress',
    },
    {
      name: 'unknown alternatives cannot win by bootstrap score',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 499, silentMilliseconds: 499, remaining: cold },
      initial: cold, alternative: cold,
    },
    {
      name: 'unknown alternatives retain bounded cold-start liveness',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 500, silentMilliseconds: 500, remaining: cold },
      initial: cold, alternative: cold, reason: 'bootstrap-overdue',
    },
    {
      name: 'fresh progress prevents an unmeasured rescue',
      progress: { remainingBytes: 100, completed: false, elapsedMilliseconds: 300, silentMilliseconds: 0, remaining: recent(100) },
      initial: recent(100), alternative: cold,
    },
    {
      name: 'startup gets one alternative delivery interval',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 99, silentMilliseconds: 99, remaining: recent(1000) },
      initial: recent(1000), alternative: recent(100),
    },
    {
      name: 'old fast evidence can revalidate a slow frontier',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 400, silentMilliseconds: 5, remaining: recent(1000) },
      initial: recent(1000), alternative: stale(100), reason: 'faster-delivery',
    },
    {
      name: 'a stale alternative can rescue a trickle before the savings disappear',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1500, silentMilliseconds: 50, remaining: recent(7000) },
      initial: cold, alternative: stale(1400), reason: 'faster-delivery',
    },
    {
      name: 'idle measured capacity can recover a proven slowdown before a full alternative interval',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1000, silentMilliseconds: 10, remaining: recent(5000) },
      initial: cold, alternative: recent(2000), reason: 'faster-delivery',
    },
    {
      name: 'early rescue cannot displace independent work on a busy stream',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1000, silentMilliseconds: 10, remaining: recent(5000) },
      initial: cold, alternative: recent(2000), unfinishedBytes: 1000,
    },
    {
      name: 'an expired rate pays its uncertainty penalty only once',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 1000, silentMilliseconds: 10, remaining: recent(7000) },
      initial: cold, alternative: stale(2000), reason: 'faster-delivery',
    },
    {
      name: 'stale speed is not counted at face value',
      progress: { remainingBytes: 1000, completed: false, elapsedMilliseconds: 400, silentMilliseconds: 5, remaining: recent(300) },
      initial: recent(1000), alternative: stale(100),
    },
  ]
  it.each(cases)('$name', ({ progress, initial, alternative, unfinishedBytes = 0, reason }) => {
    const candidate = { reservation: alternative, forecast: alternative, unfinishedBytes }
    expect(rescueDecision({ ...progress, unansweredMilliseconds: 0 }, initial, candidate)).toBe(reason)
  })
})
