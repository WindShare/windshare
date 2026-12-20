import { useCallback, useEffect, useState } from 'react'
import { DEFAULT_CRYPTO_AMOUNT } from './format'

const SECOND_MS = 1_000

interface Draft {
  preset: string | null
  customAmount: string
  displayName: string
  message: string
}

export interface RetryCooldown {
  readonly deadline: number
  readonly initialSeconds: number
}

export function remainingRetrySeconds(retry: RetryCooldown | null, now = Date.now()): number {
  if (retry === null) return 0
  return Math.max(0, Math.ceil((retry.deadline - now) / SECOND_MS))
}

// Keep only the draft and cooldown deadline above the channel switcher so switching away
// during a 429 cooldown does not keep ticking a background timer on unrelated panels.
export function useCheckoutDraft() {
  const [fields, setFields] = useState<Draft>({
    preset: DEFAULT_CRYPTO_AMOUNT, customAmount: '', displayName: '', message: '',
  })
  const [retry, setRetry] = useState<RetryCooldown | null>(null)

  const update = useCallback((patch: Partial<Draft>) => {
    setFields(previous => ({ ...previous, ...patch }))
  }, [])

  const wait = useCallback((seconds: number) => {
    if (seconds <= 0) return
    setRetry({ deadline: Date.now() + seconds * SECOND_MS, initialSeconds: seconds })
  }, [])

  const clearRetry = useCallback(() => {
    setRetry(null)
  }, [])

  return { fields, update, retry, wait, clearRetry }
}

// Tick the cooldown only while the checkout form is mounted and resync immediately
// when returning from background tabs or bfcache.
export function useRetryCountdown(retry: RetryCooldown | null, onExpired: () => void): number {
  const [tick, setTick] = useState<{ deadline: number; seconds: number } | null>(() => (
    retry === null ? null : { deadline: retry.deadline, seconds: remainingRetrySeconds(retry) }
  ))

  let seconds = 0
  if (retry !== null) {
    seconds = tick?.deadline === retry.deadline ? tick.seconds : retry.initialSeconds
  }

  useEffect(() => {
    if (retry === null) return
    const sync = () => {
      const next = remainingRetrySeconds(retry)
      if (next === 0) {
        setTick(null)
        onExpired()
        return
      }
      setTick({ deadline: retry.deadline, seconds: next })
    }
    const remaining = remainingRetrySeconds(retry)
    // Align each tick to the next second boundary so early timers do not stall on a repeated count.
    const delayMs = remaining === 0
      ? 0
      : Math.max(1, retry.deadline - Date.now() - (remaining - 1) * SECOND_MS)
    const timer = window.setTimeout(sync, delayMs)
    const onVisibility = () => {
      if (document.visibilityState === 'visible') sync()
    }
    document.addEventListener('visibilitychange', onVisibility)
    window.addEventListener('pageshow', sync)
    return () => {
      window.clearTimeout(timer)
      document.removeEventListener('visibilitychange', onVisibility)
      window.removeEventListener('pageshow', sync)
    }
  }, [retry, tick, onExpired])

  return seconds
}
