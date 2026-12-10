import { afterEach, describe, expect, it } from 'vitest'
import {
  beginConnectingMotion,
  readConnectingMotionDelayMs,
  resetConnectingMotion,
} from '../../src/ui/shell/connecting-motion'

describe('connecting motion handoff', () => {
  afterEach(() => {
    resetConnectingMotion()
  })

  it('aligns remounted connecting animations with negative elapsed delay', () => {
    let now = 1_000
    const clock = () => now

    expect(beginConnectingMotion(clock)).toBe(0)
    now = 1_420
    expect(beginConnectingMotion(clock)).toBe(-420)
    expect(readConnectingMotionDelayMs(clock)).toBe(-420)

    resetConnectingMotion()
    expect(readConnectingMotionDelayMs(clock)).toBe(0)
  })

  it('expires stale motion origins and guards against non-monotonic clocks', () => {
    let now = 5_000
    const clock = () => now

    expect(beginConnectingMotion(clock)).toBe(0)
    now = 25_000
    expect(readConnectingMotionDelayMs(clock)).toBe(0)

    now = 10_000
    expect(beginConnectingMotion(clock)).toBe(0)
    now = 9_500
    expect(readConnectingMotionDelayMs(clock)).toBe(0)
  })
})
