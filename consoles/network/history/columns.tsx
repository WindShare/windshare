import type { Locale } from '../../ui/locale'
import { Bytes } from '../../ui/layout'
import { DAY_MS } from '../accounting-day'
import { fleetRate, formatRate } from '../fleet/egress'
import { BITS_PER_MEGABIT } from '../fleet/health'
import type { TrendColumn } from '../fleet/activity-trends'
import { networkCopy } from '../locales'
import type { DailyRelayUsage } from '../model'
import type { HistoryRange, HistoryReport, Period } from './model'

const MILLIS_PER_SECOND = 1000
const SECONDS_PER_MINUTE = 60
const MIN_BAR_PERCENT = 5
type Point = Period & { usage?: DailyRelayUsage }
type Metric = {
  key: string
  scale?: string
  label: string
  read: (row: Point) => number | string | undefined
  format?: (n: number, row: Point) => string
}

function metrics(locale: Locale, fleet: boolean, range: HistoryRange): Metric[] {
  const t = networkCopy[locale]
  const rate = (bps: number) => {
    const { value, unit } = fleetRate(bps, locale)
    return value + ' ' + unit
  }
  const minutes = new Intl.NumberFormat(locale, { style: 'unit', unit: 'minute', maximumFractionDigits: 1 })
  const peak = (bps: number, row: Point) => {
    const capacity = row.relay?.traffic?.peak_capacity_mbps
    if (!capacity) return rate(bps)
    const mbps = bps / BITS_PER_MEGABIT
    const percent = formatRate(mbps / capacity * 100, locale)
    return formatRate(mbps, locale) + ' / ' + t.mbpsValue(capacity) + ' · ' + percent + '%'
  }
  const items: Metric[] = [
    { key: 'egress', label: t.peakEgress, read: r => r.relay?.traffic?.peak_egress_bps, format: peak },
    { key: 'average', scale: 'egress', label: t.averageEgress, read: r => r.relay?.traffic?.average_egress_bps, format: rate },
    { key: 'volume', label: t.egressBytes, read: r => r.relay?.traffic?.egress_bytes },
  ]
  if (fleet && range === 'days') items.push({ key: 'recorded', scale: 'volume', label: t.recordedBytes, read: r => r.usage?.bytes })
  items.push(
    { key: 'high', label: t.highLoad, read: r => r.relay?.traffic?.high_load_seconds, format: n => minutes.format(n / SECONDS_PER_MINUTE) },
    { key: 'sessions', label: t.peakSessions, read: r => r.relay?.peak_active_sessions },
    { key: 'shares', label: t.peakShares, read: r => r.relay?.peak_resident_shares },
    { key: 'refusals', label: t.admissionRefusals, read: r => r.relay?.traffic?.admission_refusals },
    { key: 'pools', label: t.fullPools, read: r => r.relay?.full_pool_samples ?? undefined },
  )
  if (fleet) items.push(
    { key: 'requests', label: t.requests, read: r => r.api?.requests },
    { key: 'server_errors', label: t.serverErrors + ' · 5xx', read: r => r.api?.server_errors },
    { key: 'rate_limited', label: t.limited + ' · 429', read: r => r.api?.rate_limited },
    { key: 'accounts_created', label: t.accountsCreated, read: r => r.api?.accounts_created },
  )
  if (fleet && range === 'days') items.push({ key: 'accounts', label: t.activeAccounts, read: r => r.usage?.accounts })
  return items
}

export function describeHistory(report: HistoryReport, range: HistoryRange, fleet: boolean, locale: Locale): TrendColumn[] {
  const t = networkCopy[locale]
  const number = new Intl.NumberFormat(locale)
  const time = new Intl.DateTimeFormat(locale, {
    timeZone: 'UTC', month: 'short', day: 'numeric',
    ...(range === 'hours' && { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }),
  })
  const usage = new Map(report.daily_relay_usage?.map(day => [day.day * DAY_MS, day]))
  const points = report.periods.map(row => ({ ...row, usage: usage.get(row.start * MILLIS_PER_SECOND) }))
  // Paired rows need a common scale to make their relative magnitudes meaningful.
  const rows = metrics(locale, fleet, range)
  const peaks = new Map<string, number>()
  for (const row of rows) {
    const scale = row.scale ?? row.key
    peaks.set(scale, Math.max(peaks.get(scale) ?? 0, ...points.map(p => Number(row.read(p) ?? 0))))
  }
  return points.map(point => {
    const { relay } = point
    const sources = relay ? t.historyCoverage(relay.complete_minutes, relay.elapsed_minutes) : t.noRelaySamples
    const stamp = time.format(point.start * MILLIS_PER_SECOND)
    const descriptions = [stamp, sources]
    const bars = rows.map(({ key, label, read, format, scale = key }) => {
      const raw = read(point)
      const text = raw === undefined ? t.noSample : format?.(Number(raw), point) ?? number.format(Number(raw))
      descriptions.push(label + ' ' + text)
      if (raw === undefined) return { key, label, value: null, height: null }
      const height = Number(raw) ? Math.max(MIN_BAR_PERCENT, 100 * Number(raw) / (peaks.get(scale) || 1)) : 0
      const value = typeof raw === 'string' ? <Bytes value={raw} /> : text
      return { key, label, value, height }
    })
    return { range: stamp, sources, bars, partial: !!relay && relay.complete_minutes < relay.elapsed_minutes,
      tick: range === 'days' ? stamp : new Date(point.start * MILLIS_PER_SECOND).toISOString().slice(11, 16),
      description: descriptions.join(', ') }
  })
}
