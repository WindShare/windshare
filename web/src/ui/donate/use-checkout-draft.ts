import { useEffect, useState } from 'react'
import { DEFAULT_CRYPTO_AMOUNT } from './format'

const SECOND_MS = 1_000

interface Draft {
  preset: string | null
  customAmount: string
  displayName: string
  message: string
}

// Keep the draft and retry deadline above the channel switcher. A verification
// token and any pending redirect belong only to the mounted form.
export function useCheckoutDraft() {
  const [fields, setFields] = useState<Draft>({
    preset: DEFAULT_CRYPTO_AMOUNT, customAmount: '', displayName: '', message: '',
  })
  const [retry, setRetry] = useState<{ deadline: number; seconds: number } | null>(null)

  useEffect(() => {
    if (retry === null) return
    const timer = window.setTimeout(() => {
      const seconds = Math.ceil((retry.deadline - Date.now()) / SECOND_MS)
      setRetry(seconds > 0 ? { deadline: retry.deadline, seconds } : null)
    }, SECOND_MS)
    return () => window.clearTimeout(timer)
  }, [retry])

  return {
    fields,
    update: (patch: Partial<Draft>) => setFields(previous => ({ ...previous, ...patch })),
    wait: (seconds: number) => setRetry({ deadline: Date.now() + seconds * SECOND_MS, seconds }),
    retrySeconds: retry?.seconds ?? 0,
  }
}
