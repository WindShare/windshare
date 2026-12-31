import type { Locale } from '../ui/locale'

export const SECONDS_PER_MINUTE = 60
export const SECONDS_PER_HOUR = 60 * SECONDS_PER_MINUTE
export const SECONDS_PER_DAY = 24 * SECONDS_PER_HOUR

export function durationFormat(locale: Locale, unitDisplay: 'short' | 'narrow' = 'short') {
  const format = (unit: string) => new Intl.NumberFormat(locale, { style: 'unit', unit, unitDisplay }).format
  const hours = format('hour')
  const minutes = format('minute')
  const seconds = format('second')

  // Node times are additive and can exceed a day even in a single UTC bucket.
  return (total: number) => {
    const h = Math.floor(total / SECONDS_PER_HOUR)
    const m = Math.floor(total % SECONDS_PER_HOUR / SECONDS_PER_MINUTE)
    const s = total % SECONDS_PER_MINUTE
    return [h > 0 && hours(h), m > 0 && minutes(m), (s > 0 || !total) && seconds(s)].filter(Boolean).join(' ')
  }
}
