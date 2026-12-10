import { describe, expect, it } from 'vitest'
import { createConnectingMotionHandoff } from '../../src/ui/shell/connecting-motion'

describe('connecting motion handoff', () => {
  it('aligns remounted connecting animations with negative elapsed delay until reset', () => {
    let now = 1_000
    const handoff = createConnectingMotionHandoff(() => now)

    expect(handoff.begin()).toBe(0)
    now = 1_420
    expect(handoff.begin()).toBe(-420)
    // Repeated reads stay idempotent so React StrictMode double-renders observe the same phase.
    expect(handoff.readDelayMs()).toBe(-420)
    expect(handoff.readDelayMs()).toBe(-420)

    handoff.reset()
    expect(handoff.readDelayMs()).toBe(0)

    now = 3_000
    expect(handoff.begin()).toBe(0)
    now = 3_250
    expect(handoff.readDelayMs()).toBe(-250)
  })

  it('isolates motion state across independent handoff instances', () => {
    let now = 1_000
    const first = createConnectingMotionHandoff(() => now)
    const second = createConnectingMotionHandoff(() => now)

    expect(first.begin()).toBe(0)
    now = 1_600
    expect(first.readDelayMs()).toBe(-600)
    expect(second.readDelayMs()).toBe(0)

    expect(second.begin()).toBe(0)
    now = 1_800
    expect(first.readDelayMs()).toBe(-800)
    expect(second.readDelayMs()).toBe(-200)

    first.reset()
    expect(first.readDelayMs()).toBe(0)
    expect(second.readDelayMs()).toBe(-200)
  })

  it('expires stale motion origins and guards against non-monotonic clocks', () => {
    let now = 5_000
    const handoff = createConnectingMotionHandoff(() => now)

    expect(handoff.begin()).toBe(0)
    now = 25_000
    expect(handoff.readDelayMs()).toBe(0)

    now = 10_000
    expect(handoff.begin()).toBe(0)
    now = 9_500
    expect(handoff.readDelayMs()).toBe(0)
  })
})
