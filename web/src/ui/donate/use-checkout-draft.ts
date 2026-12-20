import { useEffect, useState } from 'react'
import { DEFAULT_CRYPTO_AMOUNT } from './format'

const SECOND_MS = 1_000

interface Draft {
  preset: string | null
  customAmount: string
  displayName: string
  message: string
}

// Keep the draft and rate-limit cooldown above the channel switcher. Any pending
// request and navigation belong only to the mounted form.
export function useCheckoutDraft() {
  const [fields, setFields] = useState<Draft>({
    preset: DEFAULT_CRYPTO_AMOUNT, customAmount: '', displayName: '', message: '',
  })
  const [retry, setRetry] = useState<{ deadline: number; seconds: number } | null>(null)

  useEffect(() => {
    if (retry === null) return
    // Align each tick to the next second boundary so early timers do not stall on a repeated count.
    const delayMs = Math.max(1, retry.deadline - Date.now() - (retry.seconds - 1) * SECOND_MS)
    const timer = window.setTimeout(() => {
      const seconds = Math.ceil((retry.deadline - Date.now()) / SECOND_MS)
      setRetry(seconds > 0 ? { deadline: retry.deadline, seconds } : null)
    }, delayMs)
    return () => window.clearTimeout(timer)
  }, [retry])

  return {
    fields,
    update: (patch: Partial<Draft>) => setFields(previous => ({ ...previous, ...patch })),
    wait: (seconds: number) => {
      if (seconds <= 0) return
      setRetry({ deadline: Date.now() + seconds * SECOND_MS, seconds })
    },
    retrySeconds: retry?.seconds ?? 0,
  }
}
