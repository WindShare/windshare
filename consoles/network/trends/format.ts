import type { Locale } from '../../ui/locale'
import { durationFormat, SECONDS_PER_MINUTE } from '../duration'
import { fleetRate, formatRate } from '../fleet/egress'
import { BITS_PER_MEGABIT } from '../fleet/health'
import { networkCopy } from '../locales'
import { serverErrorRatio } from './api-traffic'
import type { Activity, ApiCounts, CollectionMinutes, TimeSpan } from './model'
import { collectionGap, incomplete, type Group, type Metric, type Point, type Series } from './series'

const MILLIS_PER_SECOND = 1000
const PERCENT_DIGITS = 2

export function activityDuration({ covered_seconds, window_seconds }: Activity, locale: Locale) {
  const t = networkCopy[locale]
  return covered_seconds < window_seconds
    ? t.sinceStart(Math.floor(covered_seconds / SECONDS_PER_MINUTE), covered_seconds % SECONDS_PER_MINUTE)
    : t.activityWindow(window_seconds / SECONDS_PER_MINUTE)
}

export function errorCount(counts: ApiCounts, locale: Locale, display: 'count' | 'fraction' = 'count') {
  const errors = counts.server_errors.toLocaleString(locale)
  const count = display === 'fraction' ? errors + '/' + counts.requests.toLocaleString(locale) : errors
  const rate = serverErrorRatio(counts)
  if (!rate) return count
  const minimum = 1 / (100 * 10 ** PERCENT_DIGITS)
  const tiny = rate > 0 && rate < minimum
  const percent = (tiny ? minimum : rate).toLocaleString(locale, { style: 'percent', maximumFractionDigits: PERCENT_DIGITS })
  return count + ' (' + (tiny ? '<' : '') + percent + ')'
}

export function trendFormat(locale: Locale, range: Series['range']) {
  const t = networkCopy[locale]
  const live = range === 'live'
  const labels = {
    egress: live ? t.zoneEgress : t.peakEgress, average: t.averageEgress, volume: t.egressBytes, recorded: t.recordedBytes,
    sessions: live ? t.zoneSessions : t.peakSessions, shares: live ? t.residentShares : t.peakShares, high: t.highLoad,
    created: t.accountsCreated, active: t.activeAccounts, requests: t.totalRequests, errors: t.serverErrors,
    clientRequests: t.clientRequests, nodeRequests: t.apiSources.nodes,
    limited: t.limited + ' · 429', refusals: t.admissionRefusals, connectionRefusals: t.listenerRefusals,
    pools: t.fullPools, timeoutSeconds: t.timeoutDuration,
  }
  const number = new Intl.NumberFormat(locale)
  const duration = durationFormat(locale, 'narrow')

  function utilization(bps: number, capacityMbps: number) {
    return formatRate(bps / BITS_PER_MEGABIT / capacityMbps * 100, locale) + '%'
  }

  function capacityRate(bps: number, capacityMbps: number) {
    return formatRate(bps / BITS_PER_MEGABIT, locale) + ' / ' + t.mbpsValue(capacityMbps)
  }

  function value(key: Metric, n: number | bigint, capacity?: number) {
    if (typeof n === 'bigint') return number.format(n) + ' B'
    if (key === 'timeoutSeconds' || key === 'high') return duration(n)
    if (key !== 'egress' && key !== 'average') return number.format(n)
    if (key === 'egress' && capacity) {
      return capacityRate(n, capacity) + ' · ' + utilization(n, capacity)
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
  const dateTime = new Intl.DateTimeFormat(locale, {
    timeZone: live ? undefined : 'UTC', month: 'numeric', day: 'numeric',
    hour: '2-digit', minute: '2-digit', second: live ? '2-digit' : undefined, hourCycle: 'h23',
  })
  const peak = range === 'hours' ? dateTime : stamp
  const clock = new Intl.DateTimeFormat(locale, { timeZone: 'UTC', timeStyle: 'medium', hourCycle: 'h23' })
  const timeoutStamp = new Intl.DateTimeFormat(locale, {
    timeZone: 'UTC', month: 'numeric', day: 'numeric',
    hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
  })

  function timeout({ coverage }: Point) {
    if (coverage?.kind !== 'period' || coverage.scope !== 'node' || !coverage.longest_timeout) return
    const { start, end } = coverage.longest_timeout
    const from = clock.format(start * MILLIS_PER_SECOND)
    const to = clock.format(end * MILLIS_PER_SECOND)
    return t.periodTimeout + ' ' + from + '–' + (to === '00:00:00' ? '24:00:00' : to) + ' UTC'
  }

  function time({ start, end }: Pick<Point, 'start' | 'end'>) {
    const first = stamp.format(start * MILLIS_PER_SECOND)
    if (end === undefined) return first
    const span = start === end ? first : first + ' – ' + stamp.format(end * MILLIS_PER_SECOND)
    return end - start + 1 < SECONDS_PER_MINUTE ? span + ' · ' + t.partialMinute : span
  }

  function collection({ lost, unknown }: CollectionMinutes) {
    return [lost && t.collectionLost(lost), unknown && t.collectionUnknown(unknown)].filter(Boolean).join(' · ')
  }

  function apiCollection(api: CollectionMinutes) {
    return [t.apiCollected(api.collected, api.expected), collection(api)].filter(Boolean).join(' · ')
  }

  function sources({ coverage, values }: Point, includeCollection = true) {
    if (!coverage) return values.sessions === undefined ? t.noRelaySamples : t.noCoverage
    if (coverage.kind === 'minute') return t.relaySources(coverage.reporting, coverage.sampled, coverage.enabled)
    const { expected, collected } = coverage.collection
    if (!expected) return t.collectingMinutes
    if (collected < expected && coverage.sampled_minutes === collected) {
      return includeCollection ? collection(coverage.collection) : ''
    }
    const counts = collected && t.historyCoverage(coverage.heartbeat_minutes, coverage.sampled_minutes, collected, coverage.scope)
    return [counts, includeCollection && collection(coverage.collection)].filter(Boolean).join(' · ')
  }

  function detail(point: Point, group: Group | 'today') {
    const { apiCoverage, coverage } = point
    const api = apiCoverage && collectionGap(apiCoverage) ? apiCoverage : undefined
    if (group === 'growth') return api && apiCollection(api)
    if (!api || (group !== 'service' && group !== 'today')) return [sources(point), timeout(point)].filter(Boolean).join(' · ')
    if (group === 'today' && (!coverage || !incomplete(coverage))) return apiCollection(api)
    const shared = coverage?.kind === 'period'
      && coverage.collection.lost === api.lost && coverage.collection.unknown === api.unknown
    if (shared && group === 'today') return sources(point)
    return [sources(point, !shared), apiCollection(api)].filter(Boolean).join(' · ')
  }

  const intervals = { live: t.localMinute, hours: t.hourly, days: t.daily }
  return {
    labels, peakLabels: t.peakWindows, value, utilization, capacityRate, time, sources, timeout, detail, collection,
    fleetTimeout: range === 'days' ? t.dailyTimeout : t.hourlyTimeout,
    timeoutRange: ({ start, end }: TimeSpan) => timeoutStamp.formatRange(start * MILLIS_PER_SECOND, end * MILLIS_PER_SECOND),
    gapRange: ({ start, end }: TimeSpan) => dateTime.formatRange(start * MILLIS_PER_SECOND, end * MILLIS_PER_SECOND),
    tick: (point: Point) => tick.format((point.end ?? point.start) * MILLIS_PER_SECOND),
    peak: (point: Pick<Point, 'start'>) => peak.format(point.start * MILLIS_PER_SECOND),
    snapshot: (at: number) => t.pinnedSnapshot(dateTime.format(at * MILLIS_PER_SECOND)),
    interval: intervals[range],
  }
}

export type TrendFormat = ReturnType<typeof trendFormat>
