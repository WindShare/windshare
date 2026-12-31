import { SECONDS_PER_DAY } from '../duration.ts'
import { rankedRefusals } from '../fleet/refusals.ts'
import { apiSummary } from './api-summary.ts'
import { apiTraffic } from './api-traffic.ts'
import { relayIncidents } from './incidents.ts'
import type { Activity, ActivityMinute, ApiCounts, CollectionMinutes, HistoryRange, HistoryReport, Period, RefusalTotals, Reporting } from './model'

type Coverage =
  | { kind: 'openMinute' | 'closedMinute'; reporting: number; sampled: number; enabled: number | null }
  | ({ kind: 'period' } & Reporting)

type CoverageStatus = 'none' | 'partial' | 'unknown' | 'collecting' | 'complete'

type Values = {
  egress?: number
  average?: number
  volume?: bigint
  recorded?: bigint
  sessions?: number
  shares?: number
  high?: number
  timeoutSeconds?: number
  timedOutNodes?: number
  requests?: number
  clientRequests?: number
  nodeRequests?: number
  errors?: number
  limited?: number
  refusals?: number
  connectionRefusals?: number
  pools?: number
  created?: number
  active?: number
}

export type Metric = keyof Values
export type Point = {
  start: number
  end?: number
  api?: ActivityMinute | Period['api']
  observation?: CollectionMinutes
  listener?: ReturnType<typeof rankedRefusals> & { partial: boolean }
  coverage?: Coverage
  nodePeak?: { window: 'fiveSeconds' | 'heartbeat'; bps: number; capacityMbps: number }
  values: Values
}

export type Series = {
  range: 'live' | HistoryRange
  scope: 'fleet' | 'node'
  points: (Point | null)[]
}

export function incomplete(coverage: Coverage) {
  if (coverage.kind === 'openMinute') return false
  if (coverage.kind === 'period') return coverage.sampled_minutes < coverage.observed_minutes
  return coverage.sampled < coverage.reporting
    || (coverage.enabled !== null && coverage.reporting !== coverage.enabled)
}

export function collectionGap(minutes?: CollectionMinutes) {
  return !!minutes && minutes.collected < minutes.expected
}

export type PeriodState = 'current' | 'awaitingSample' | 'closed'

// A later closed minute settles every preceding gap even if the longest
// timeout and number of affected relays both stay unchanged.
export function periodState(points: Series['points'], point: Point): PeriodState {
  if (points.at(-1)?.start === point.start) return 'current'
  const seen = point.observation
  if (seen && seen.collected === seen.expected) return 'closed'
  return points.some(p => p && p.start > point.start && p.observation?.collected) ? 'closed' : 'awaitingSample'
}

export function partialGroup(point: Point, group: Group) {
  return collectionGap(point.observation) || (group !== 'growth' && !!point.coverage && incomplete(point.coverage))
}

function incidentGap(point: Point) {
  const { observation, coverage, values } = point
  if (!observation || partialGroup(point, 'service')) return true
  if (observation.expected && (values.errors === undefined || values.limited === undefined)) return true
  // A relay may be absent from the roster for the entire hour. Only
  // require its counters for closed minutes when it was expected.
  if (coverage?.kind !== 'period') return values.sessions !== undefined
  if (!coverage.observed_minutes) return false
  if (coverage.scope === 'fleet' && coverage.timed_out_nodes === null) return true
  return values.pools === undefined || values.high === undefined || values.refusals === undefined ||
    !point.listener || point.listener.partial
}

export function incidentCoverage(points: Series['points']) {
  const observed = points.filter(point => point !== null)
  if (!observed.some(({ values }) => values.requests !== undefined || values.sessions !== undefined || values.timeoutSeconds || values.timedOutNodes)) {
    return 'empty'
  }
  // An open minute can contribute incidents before coverage is known.
  if (!observed.some(point => point.observation?.collected) || observed.some(incidentGap)) return 'partial'
  return 'complete'
}

function apiValues(api: (ApiCounts & { accounts_created: number }) | null) {
  return { requests: api?.requests, errors: api?.server_errors, limited: api?.rate_limited, created: api?.accounts_created }
}

export function liveSeries(activity: Activity, enabled: number | null): Series {
  return {
    range: 'live', scope: 'fleet',
    points: activity.minutes.map((minute, index, minutes) => {
      if (!minute) return null
      const relay = minute.relay
      const intervals = relay?.intervals
      const { client, nodes } = apiTraffic([minute])
      return {
        start: minute.first_second, end: minute.last_second, api: minute,
        // Only the final UTC slot is open, even at :59. API traffic can precede the first heartbeat.
        coverage: {
          kind: index === minutes.length - 1 ? 'openMinute' : 'closedMinute',
          reporting: relay?.reporting_relays ?? 0, sampled: intervals?.sampled_relays ?? 0, enabled,
        },
        values: {
          ...apiValues(minute),
          clientRequests: client.requests, nodeRequests: nodes.requests,
          sessions: relay?.active_sessions, shares: relay?.resident_shares,
          egress: intervals?.egress_bps, refusals: intervals?.admission_refusals,
        },
      }
    }),
  }
}

function nodePeak(relay: Period['relay']): Point['nodePeak'] {
  const burst = relay?.peak_5s
  const interval = relay?.traffic
  // A missed window or a mid-period upgrade can leave a higher observed
  // heartbeat rate. Keep the winning rate, resolution and capacity together.
  if (burst && (!interval || burst.bps >= interval.peak_egress_bps)) {
    return { window: 'fiveSeconds', bps: burst.bps, capacityMbps: burst.capacity_mbps }
  }
  if (interval?.peak_capacity_mbps) {
    return { window: 'heartbeat', bps: interval.peak_egress_bps, capacityMbps: interval.peak_capacity_mbps }
  }
}

function listenerCounts(report: RefusalTotals, seconds: number): Point['listener'] {
  const { senders, receivers, controls, attempt_rate, public: ceiling } = report
  return {
    ...rankedRefusals({ senders, receivers, controls, attempt_rate: attempt_rate?.count, public: ceiling?.count }),
    partial: [report, attempt_rate, ceiling].some(sample => sample && sample.sampled_seconds < seconds),
  }
}

export function historyPoint({ start, coverage, relay, api, observation }: Period, scope: Series['scope']): Point {
  const traffic = relay?.traffic
  const peak = scope === 'node' ? nodePeak(relay) : undefined
  const listener = traffic?.connection_refusals && listenerCounts(traffic.connection_refusals, traffic.sampled_seconds)
  return {
    start, nodePeak: peak, listener, api: scope === 'fleet' ? api : undefined,
    observation,
    coverage: coverage ? { kind: 'period', ...coverage } : undefined,
    values: {
      ...apiValues(scope === 'fleet' ? api : null),
      egress: peak?.bps ?? traffic?.peak_egress_bps, average: traffic?.average_egress_bps,
      volume: traffic ? BigInt(traffic.egress_bytes) : undefined,
      // A UTC minute boundary can separate receipts just 61 seconds apart.
      // Only the collector knows how long each relay was actually overdue.
      timeoutSeconds: coverage?.scope === 'node' ? coverage.timeout_seconds ?? undefined : undefined,
      timedOutNodes: coverage?.scope === 'fleet' ? coverage.timed_out_nodes ?? undefined : undefined,
      sessions: relay?.peak_active_sessions, shares: relay?.peak_resident_shares,
      high: traffic?.high_load_seconds, pools: relay?.full_pool_samples ?? undefined,
      refusals: traffic?.admission_refusals, connectionRefusals: listener?.total,
    },
  }
}

export function historySeries(report: HistoryReport, range: HistoryRange, scope: Series['scope']): Series {
  // Accounting days can arrive in reverse order and skip dates that aren't available.
  const usage = new Map(report.daily_relay_usage?.map(day => [day.day * SECONDS_PER_DAY, day]))
  return {
    range, scope,
    points: report.periods.map(period => {
      const point = historyPoint(period, scope)
      const day = scope === 'fleet' && range === 'days' ? usage.get(period.start) : undefined
      if (day) {
        point.values.recorded = BigInt(day.bytes)
        point.values.active = day.accounts
      }
      return point
    }),
  }
}

const peaks = ['egress', 'sessions', 'shares'] as const
const apiMetrics = ['requests', 'errors', 'limited'] as const
const counters = [...apiMetrics, 'clientRequests', 'nodeRequests', ...relayIncidents, 'created', 'high', 'timeoutSeconds'] as const

// The current minute may still be waiting for its first request.
export function missingClosedMinutes(minutes: readonly unknown[]) {
  return minutes.some((minute, index) => minute === null && index < minutes.length - 1)
}

function liveCoverage(points: Series['points']): CoverageStatus {
  if (!points.some(point => point?.values.sessions !== undefined)) return 'none'
  if (missingClosedMinutes(points)) return 'partial'
  const closed = points.flatMap(point => point?.coverage?.kind === 'closedMinute' ? point.coverage : [])
  if (!closed.length) return 'collecting'
  if (closed.some(report => !report.reporting || incomplete(report))) return 'partial'
  if (closed.some(report => report.enabled === null)) return 'unknown'
  return 'complete'
}

function historyCoverage(observed: Point[]): CoverageStatus {
  const reports = observed.flatMap(point => point.coverage ?? [])
  if (reports.some(incomplete) || observed.some(point => collectionGap(point.observation))) return 'partial'
  if (!observed.some(point => point.values.sessions !== undefined)) return 'none'
  if (reports.some(report => report.kind === 'period' && !report.observed_minutes)) return 'collecting'
  return 'complete'
}

// Per-day unique accounts aren't additive. Period averages lack fleet minute weights.
type Totals = Omit<Values, 'active' | 'average'>

function accumulate(totals: Totals, values: Values) {
  for (const key of peaks) {
    const n = values[key]
    if (n !== undefined) totals[key] = Math.max(totals[key] ?? 0, n)
  }
  for (const key of counters) {
    const n = values[key]
    if (n !== undefined) totals[key] = (totals[key] ?? 0) + n
  }
  for (const key of ['volume', 'recorded'] as const) {
    const n = values[key]
    if (n !== undefined) totals[key] = (totals[key] ?? 0n) + n
  }
}

export function samplesFor(points: Series['points'], metric: Metric) {
  let samples = 0
  let expected = 0
  for (const point of points) {
    if (!point || point.coverage?.kind === 'openMinute') continue
    const { coverage, values } = point
    if (values[metric] !== undefined) samples++
    else if (coverage?.kind === 'period' && !coverage.observed_minutes) continue
    else if (!coverage && point.end === undefined && values.sessions === undefined
      && (metric === 'volume' || metric === 'high' || metric === 'shares')) continue
    expected++
  }
  return { samples, expected }
}

export function summarize(series: Series) {
  const observed = series.points.filter(point => point !== null)
  const values: Totals = {}
  const observation: CollectionMinutes = { expected: 0, collected: 0 }
  for (const point of observed) {
    accumulate(values, point.values)
    const minutes = point.observation
    if (minutes) {
      observation.expected += minutes.expected
      observation.collected += minutes.collected
    }
  }
  const peakWindow = observed.find(point => point.nodePeak && point.nodePeak.bps === values.egress)?.nodePeak?.window
  const coverage = series.range === 'live' ? liveCoverage(series.points) : historyCoverage(observed)
  return { values, peakWindow, coverage, observed: observed.length, observation, api: apiSummary(observed) }
}

export type Summary = ReturnType<typeof summarize>
export type Group = 'bandwidth' | 'load' | 'growth' | 'service'

export function isLiveRelayTrend(series: Series, group: Group) {
  return series.range === 'live' && (group === 'bandwidth' || group === 'load')
}

export function selectedIndex(series: Series, group: Group, start?: number) {
  const { points } = series
  const index = start === undefined ? -1 : points.findIndex(point => point?.start === start)
  if (index >= 0) return index
  // A closed minute may be missing reports, but its measured values (including zero) still count.
  const last = points.length - 1
  if (isLiveRelayTrend(series, group)) {
    const metric = group === 'bandwidth' ? 'egress' : 'sessions'
    for (let i = last; i >= 0; i--) {
      const point = points[i]
      if (point?.coverage?.kind === 'closedMinute' && point.values[metric] !== undefined) return i
    }
  }
  let latest = last
  while (latest >= 0 && !points[latest]) latest--
  return latest
}

const liveMetrics: Record<Group, Metric[]> = {
  bandwidth: ['egress'],
  load: ['sessions', 'shares'],
  growth: ['created'],
  service: ['clientRequests', 'nodeRequests', 'errors', 'limited', 'refusals'],
}

const nodeMetrics: Record<Group, Metric[]> = {
  bandwidth: ['egress', 'average', 'volume'],
  load: ['sessions', 'shares', 'high'],
  growth: [],
  service: [...relayIncidents],
}

const hourlyMetrics: Record<Group, Metric[]> = {
  ...nodeMetrics,
  growth: liveMetrics.growth,
  service: [...apiMetrics, ...relayIncidents],
}

const dailyMetrics: Record<Group, Metric[]> = {
  ...hourlyMetrics,
  bandwidth: [...hourlyMetrics.bandwidth, 'recorded'],
  growth: ['created', 'active'],
}

export function metrics({ range, scope, points }: Series, group: Group): readonly Metric[] {
  const timeouts = scope === 'fleet' ? 'timedOutNodes' : 'timeoutSeconds'
  if (range !== 'live' && group === 'load' && points.some(point => point?.values[timeouts])) {
    return points.some(point => point?.values.sessions !== undefined) ? [...nodeMetrics.load, timeouts] : [timeouts]
  }
  if (scope === 'node') return nodeMetrics[group]
  if (range === 'live') return liveMetrics[group]
  return range === 'days' ? dailyMetrics[group] : hourlyMetrics[group]
}
