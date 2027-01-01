import type { Locale } from '../../ui/locale'
import type { Series } from './series'

const MILLIS_PER_SECOND = 1000
const date = { month: 'short', day: 'numeric' } as const
const hour = { ...date, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' } as const

// An hour identifies an instant, even when two local hours share a wall clock
// reading. A day identifies a UTC accounting date and must never shift.
export function trendClock(locale: Locale, range: Series['range'], localZone?: string) {
  const formatter = (options: Intl.DateTimeFormatOptions) => {
    const fmt = new Intl.DateTimeFormat(locale, options)
    return (seconds: number) => fmt.format(seconds * MILLIS_PER_SECOND)
  }
  if (range === 'days') {
    const tick = formatter({ ...date, timeZone: 'UTC' })
    return { tick, stamp: (seconds: number) => tick(seconds) + ' UTC' }
  }

  const tick = formatter({ timeZone: localZone, timeStyle: 'short', hourCycle: 'h23' })
  if (range === 'live') {
    return { tick, stamp: formatter({ timeZone: localZone, timeStyle: 'medium', hourCycle: 'h23' }) }
  }
  const stamp = formatter({ ...hour, timeZone: localZone, timeZoneName: 'shortOffset' })
  const utc = formatter({ ...hour, timeZone: 'UTC' })
  return { tick, stamp, reference: (seconds: number) => utc(seconds) + ' UTC' }
}
