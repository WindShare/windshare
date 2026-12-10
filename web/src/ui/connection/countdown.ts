import { useCallback, useSyncExternalStore } from 'react'
import { systemReconnectClock } from '../../receiver/recovery-clock'

const MILLISECONDS_PER_SECOND = 1_000
const MINIMUM_TICK_DELAY_MILLISECONDS = 1

export interface CountdownTimerSource {
  now(): number
  schedule(callback: () => void, milliseconds: number): () => void
}

const systemCountdownTimer: CountdownTimerSource = {
  now: () => systemReconnectClock.now(),
  schedule: (callback, milliseconds) => {
    const timer = globalThis.setTimeout(callback, milliseconds)
    return () => globalThis.clearTimeout(timer)
  },
}

const getServerSnapshot = (): number => 0

export function countdownSecondsRemaining(retryAt: number | undefined, now: number): number {
  if (retryAt === undefined) return 0
  const remaining = retryAt - now
  if (!Number.isFinite(remaining) || remaining <= 0) return 0
  return Math.ceil(remaining / MILLISECONDS_PER_SECOND)
}

export function nextCountdownTickDelay(retryAt: number | undefined, now: number): number | null {
  if (retryAt === undefined) return null
  const remaining = retryAt - now
  if (!Number.isFinite(remaining) || remaining <= 0) return null
  const displayedSeconds = Math.ceil(remaining / MILLISECONDS_PER_SECOND)
  const nextBoundaryRemaining = (displayedSeconds - 1) * MILLISECONDS_PER_SECOND
  // Align wakes to the next displayed-second boundary so short cooldowns unlock
  // on time, while clamping >= 1ms avoids spinning if a timer fires slightly early.
  const delay = Math.ceil(remaining - nextBoundaryRemaining)
  return Math.min(MILLISECONDS_PER_SECOND, Math.max(MINIMUM_TICK_DELAY_MILLISECONDS, delay))
}

export function subscribeCountdownSeconds(
  retryAt: number | undefined,
  onChange: () => void,
  source: CountdownTimerSource = systemCountdownTimer,
): () => void {
  if (retryAt === undefined || !Number.isFinite(retryAt)) return () => undefined
  let active = true
  let cancelTimer: (() => void) | undefined
  let lastSeconds = countdownSecondsRemaining(retryAt, source.now())

  const scheduleNext = () => {
    if (!active) return
    const delay = nextCountdownTickDelay(retryAt, source.now())
    if (delay === null) return
    cancelTimer = source.schedule(tick, delay)
  }

  const tick = () => {
    cancelTimer = undefined
    if (!active) return
    const currentSeconds = countdownSecondsRemaining(retryAt, source.now())
    if (currentSeconds !== lastSeconds) {
      lastSeconds = currentSeconds
      onChange()
    }
    scheduleNext()
  }

  scheduleNext()
  return () => {
    active = false
    cancelTimer?.()
    cancelTimer = undefined
  }
}

/**
 * Subscribe to remaining whole seconds until `retryAt` without requiring callers to remount on `key={retryAt}`.
 * Reading the live clock via `useSyncExternalStore` avoids stale mount timestamps across deadline transitions
 * and lets React's post-subscribe snapshot verification recover when `retryAt` expires between render and commit.
 */
export function useCountdownSeconds(
  retryAt: number | undefined,
  source: CountdownTimerSource = systemCountdownTimer,
): number {
  const subscribe = useCallback(
    (onChange: () => void) => subscribeCountdownSeconds(retryAt, onChange, source),
    [retryAt, source],
  )
  return useSyncExternalStore(
    subscribe,
    () => (retryAt === undefined ? 0 : countdownSecondsRemaining(retryAt, source.now())),
    getServerSnapshot,
  )
}
