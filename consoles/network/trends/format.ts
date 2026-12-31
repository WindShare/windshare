import type { Locale } from '../../ui/locale'
import { fleetRate, formatRate } from '../fleet/egress'
import { BITS_PER_MEGABIT } from '../fleet/health'
import { networkCopy } from '../locales'
import { SECONDS_PER_MINUTE, type Metric, type Point, type Series } from './series'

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
    limited: t.limited + ' · 429', refusals: t.admissionRefusals, pools: t.fullPools,
  }
  const number = new Intl.NumberFormat(locale)
  const minutes = new Intl.NumberFormat(locale, { style: 'unit', unit: 'minute', maximumFractionDigits: 1 })
  const seconds = new Intl.NumberFormat(locale, { style: 'unit', unit: 'second' })

  function utilization(bps: number, capacityMbps: number) {
    return formatRate(bps / BITS_PER_MEGABIT / capacityMbps * 100, locale) + '%'
  }

  function value(key: Metric, n: number | bigint, capacity?: number) {
    if (typeof n === 'bigint') return number.format(n) + ' B'
    if (key === 'high') return n > 0 && n < SECONDS_PER_MINUTE ? seconds.format(n) : minutes.format(n / SECONDS_PER_MINUTE)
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

  function time({ start, end }: Point) {
    const first = stamp.format(start * MILLIS_PER_SECOND)
    if (end === undefined) return first
    const span = start === end ? first : first + ' – ' + stamp.format(end * MILLIS_PER_SECOND)
    return end - start + 1 < SECONDS_PER_MINUTE ? span + ' · ' + t.partialMinute : span
  }

  function sources({ coverage }: Point) {
    if (!coverage) return t.noRelaySamples
    if (coverage.kind === 'minute') return t.relaySources(coverage.reporting, coverage.sampled, coverage.enabled)
    switch (coverage.state) {
      case 'partial': return t.historyCoverage(coverage.complete, coverage.elapsed)
      case 'collecting': return t.collectingMinutes(coverage.minutes)
      case 'complete': return t.historyCoverage(coverage.minutes, coverage.minutes)
    }
  }

  const intervals = { live: t.localMinute, hours: t.hourly, days: t.daily }
  return {
    labels, peakLabels: t.peakWindows, value, utilization, time, sources,
    tick: (point: Point) => tick.format((point.end ?? point.start) * MILLIS_PER_SECOND),
    interval: intervals[range],
  }
}

export type TrendFormat = ReturnType<typeof trendFormat>
