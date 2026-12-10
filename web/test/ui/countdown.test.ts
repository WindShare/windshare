import { describe, expect, it, vi } from 'vitest'
import {
  countdownSecondsRemaining,
  nextCountdownTickDelay,
  subscribeCountdownSeconds,
  type CountdownTimerSource,
} from '../../src/ui/connection/countdown'

interface ScheduledTimer {
  readonly at: number
  readonly run: () => void
  cancelled: boolean
}

function createFakeTimerSource(initialNow: number) {
  let now = initialNow
  const timers: ScheduledTimer[] = []

  const source: CountdownTimerSource = {
    now: () => now,
    schedule: (callback, milliseconds) => {
      const entry: ScheduledTimer = { at: now + milliseconds, run: callback, cancelled: false }
      timers.push(entry)
      return () => { entry.cancelled = true }
    },
  }

  const activeTimers = () => timers.filter(entry => !entry.cancelled)

  const advanceTo = (targetNow: number) => {
    while (true) {
      const next = activeTimers()
        .filter(entry => entry.at <= targetNow)
        .sort((left, right) => left.at - right.at)[0]
      if (next === undefined) break
      next.cancelled = true
      now = next.at
      next.run()
    }
    now = targetNow
  }

  const fireNextAt = (actualNow: number) => {
    const next = activeTimers().sort((left, right) => left.at - right.at)[0]
    if (next === undefined) throw new Error('Expected an active countdown timer')
    next.cancelled = true
    now = actualNow
    next.run()
  }

  return {
    source,
    getNow: () => now,
    setNow: (value: number) => { now = value },
    activeCount: () => activeTimers().length,
    advanceTo,
    fireNextAt,
  }
}

describe('countdown timing and subscription', () => {
  it('computes remaining whole seconds and boundary-aligned tick delays', () => {
    expect(countdownSecondsRemaining(undefined, 15_000)).toBe(0)
    expect(countdownSecondsRemaining(Number.NaN, 15_000)).toBe(0)
    expect(countdownSecondsRemaining(Number.POSITIVE_INFINITY, 15_000)).toBe(0)
    expect(countdownSecondsRemaining(15_000, 15_000)).toBe(0)
    expect(countdownSecondsRemaining(14_999, 15_000)).toBe(0)

    expect(countdownSecondsRemaining(16_600, 15_000)).toBe(2)
    expect(nextCountdownTickDelay(16_600, 15_000)).toBe(600)

    expect(countdownSecondsRemaining(16_000, 15_000)).toBe(1)
    expect(nextCountdownTickDelay(16_000, 15_000)).toBe(1_000)

    expect(countdownSecondsRemaining(15_005, 15_000)).toBe(1)
    expect(nextCountdownTickDelay(15_005, 15_000)).toBe(5)

    // Sub-millisecond overshoot above a second boundary clamps to 1ms instead of 0ms.
    expect(countdownSecondsRemaining(16_000.2, 15_000)).toBe(2)
    expect(nextCountdownTickDelay(16_000.2, 15_000)).toBe(1)

    expect(nextCountdownTickDelay(undefined, 15_000)).toBeNull()
    expect(nextCountdownTickDelay(15_000, 15_000)).toBeNull()
  })

  it('tracks a new deadline against live clock time and stops once expired', () => {
    const fake = createFakeTimerSource(15_000)
    const retryAt = 16_600
    const observed: number[] = [countdownSecondsRemaining(retryAt, fake.getNow())]
    const onChange = vi.fn(() => {
      observed.push(countdownSecondsRemaining(retryAt, fake.getNow()))
    })

    const unsubscribe = subscribeCountdownSeconds(retryAt, onChange, fake.source)
    expect(observed).toEqual([2])
    expect(fake.activeCount()).toBe(1)

    fake.advanceTo(15_599)
    expect(onChange).toHaveBeenCalledTimes(0)

    fake.advanceTo(15_600)
    expect(observed).toEqual([2, 1])
    expect(fake.activeCount()).toBe(1)

    fake.advanceTo(16_600)
    expect(observed).toEqual([2, 1, 0])
    expect(fake.activeCount()).toBe(0)

    unsubscribe()
  })

  it('handles slightly early timer wakes without spurious notifications or tight loops', () => {
    const fake = createFakeTimerSource(15_000)
    const retryAt = 16_600
    const observed: number[] = []
    const onChange = vi.fn(() => {
      observed.push(countdownSecondsRemaining(retryAt, fake.getNow()))
    })

    const unsubscribe = subscribeCountdownSeconds(retryAt, onChange, fake.source)
    // Wake 0.2ms early: still 2s remaining, so suppress notification and schedule a 1ms retry.
    fake.fireNextAt(15_599.8)
    expect(onChange).toHaveBeenCalledTimes(0)
    expect(fake.activeCount()).toBe(1)

    fake.advanceTo(15_601)
    expect(observed).toEqual([1])

    // Integer-ms scheduling from 15_600.8ms fires at 16_600.8ms, crossing 0 in a single wake.
    fake.advanceTo(16_601)
    expect(observed).toEqual([1, 0])
    expect(fake.activeCount()).toBe(0)

    unsubscribe()
  })

  it('schedules nothing when deadline is absent or already expired, and cancels timers on unsubscribe', () => {
    const fake = createFakeTimerSource(30_010)
    const onChange = vi.fn()

    const unsubUndefined = subscribeCountdownSeconds(undefined, onChange, fake.source)
    expect(fake.activeCount()).toBe(0)
    unsubUndefined()

    // Deadline already expired by subscribe time: live snapshot reads 0 and no timer is left behind.
    const unsubExpired = subscribeCountdownSeconds(30_005, onChange, fake.source)
    expect(countdownSecondsRemaining(30_005, fake.getNow())).toBe(0)
    expect(fake.activeCount()).toBe(0)
    unsubExpired()

    // Synchronous unsubscribe from inside onChange must not schedule a leaked follow-up timer.
    fake.setNow(10_000)
    const cancelRef: { current?: () => void } = {}
    cancelRef.current = subscribeCountdownSeconds(12_500, () => {
      onChange()
      cancelRef.current?.()
    }, fake.source)
    expect(fake.activeCount()).toBe(1)

    fake.advanceTo(10_500)
    expect(onChange).toHaveBeenCalledTimes(1)
    expect(fake.activeCount()).toBe(0)
  })
})
