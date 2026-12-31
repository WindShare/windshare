import type { Locale } from '../../ui/locale'
import { durationFormat, SECONDS_PER_MINUTE } from '../duration'
import { fleetRate, formatRate } from '../fleet/egress'
import { BITS_PER_MEGABIT } from '../fleet/health'
import { networkCopy } from '../locales'
import type { Metric, Point, Series } from './series'

const MILLIS_PER_SECOND = 1000
const PERCENT_DIGITS = 2

export function errorRate(errors: number, requests: number, locale: Locale) {
  const rate = errors / requests
  const minimum = 1 / (100 * 10 ** PERCENT_DIGITS)
  const tiny = rate > 0 && rate < minimum
  const percent = (tiny ? minimum : rate).toLocaleString(locale, { style: 'percent', maximumFractionDigits: PERCENT_DIGITS })
  return tiny ? '<' + percent : percent
}

export function trendFormat(locale: Locale, range: Series['range']) {
  const t = networkCopy[locale]
  const live = range === 'live'
  const labels = {
    egress: live ? t.zoneEgress : t.peakEgress, average: t.averageEgress, volume: t.egressBytes, recorded: t.recordedBytes,
    sessions: live ? t.zoneSessions : t.peakSessions, shares: live ? t.residentShares : t.peakShares, high: t.highLoad,
    created: t.accountsCreated, active: t.activeAccounts, requests: t.requests, errors: t.serverErrors,
    limited: t.limited + ' · 429', refusals: t.admissionRefusals, pools: t.fullPools, gapMinutes: t.missingTime,
  }
  const number = new Intl.NumberFormat(locale)
  const duration = durationFormat(locale, 'narrow')
  const minutes = new Intl.NumberFormat(locale, { style: 'unit', unit: 'minute', unitDisplay: 'narrow' })

  function utilization(bps: number, capacityMbps: number) {
    return formatRate(bps / BITS_PER_MEGABIT / capacityMbps * 100, locale) + '%'
  }

  function value(key: Metric, n: number | bigint, capacity?: number) {
    if (typeof n === 'bigint') return number.format(n) + ' B'
    if (key === 'gapMinutes') return n ? duration(n * SECONDS_PER_MINUTE) : minutes.format(0)
    if (key === 'high') return duration(n)
    if (key !== 'egress' && key !== 'average') return number.format(n)
    if (key === 'egress' && capacity) {
      const mbps = n / BITS_PER_MEGABIT
      return formatRate(mbps, locale) + ' / ' + t.mbpsValue(capacity) + ' · ' + utilization(n, capacity)
    }
    const rate = fleetRate(n, locale)
    return rate.value + ' ' + rate.unit
  }

  const stamp = new Intl.DateTimeFormat(locale, live
    ? { timeStyle: 'medium', hourCycle: 'h23' }
    : { timeZone: 'UTC', month: 'short', day: 'numeric',
      ...(range === 'hours' && { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }) })
  const tick = new Intl.DateTimeFormat(locale, range === 'days'
    ? { timeZone: 'UTC', month: 'short', day: 'numeric' }
    : { timeZone: live ? undefined : 'UTC', timeStyle: 'short', hourCycle: 'h23' })
  const clock = new Intl.DateTimeFormat(locale, { timeZone: 'UTC', timeStyle: 'short', hourCycle: 'h23' })

  function gap({ coverage }: Point) {
    if (coverage?.kind !== 'period' || coverage.scope !== 'node' || !coverage.longest_gap) return
    const { start, end } = coverage.longest_gap
    const from = clock.format(start * MILLIS_PER_SECOND)
    const to = clock.format(end * MILLIS_PER_SECOND)
    return t.longestGap + ' ' + from + '–' + (to === '00:00' ? '24:00' : to) + ' UTC'
  }

  function time({ start, end }: Point) {
    const first = stamp.format(start * MILLIS_PER_SECOND)
    if (end === undefined) return first
    const span = start === end ? first : first + ' – ' + stamp.format(end * MILLIS_PER_SECOND)
    return end - start + 1 < SECONDS_PER_MINUTE ? span + ' · ' + t.partialMinute : span
  }

  function sources({ coverage, values }: Point) {
    if (!coverage) return values.sessions === undefined ? t.noRelaySamples : t.noCoverage
    if (coverage.kind === 'minute') return t.relaySources(coverage.reporting, coverage.sampled, coverage.enabled)
    if (!coverage.expected_minutes) return t.collectingMinutes
    return t.historyCoverage(coverage.heartbeat_minutes, coverage.sampled_minutes, coverage.expected_minutes, coverage.scope)
  }

  const intervals = { live: t.localMinute, hours: t.hourly, days: t.daily }
  return {
    labels, peakLabels: t.peakWindows, value, utilization, time, sources, gap,
    tick: (point: Point) => tick.format((point.end ?? point.start) * MILLIS_PER_SECOND),
    interval: intervals[range],
  }
}

export type TrendFormat = ReturnType<typeof trendFormat>
