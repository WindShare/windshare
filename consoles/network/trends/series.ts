import type { Activity, ApiCounts, ConnectionRefusals } from '../model'
import type { HistoryRange, HistoryReport, Period, RefusalTotals } from './model'

export const SECONDS_PER_MINUTE = 60
const SECONDS_PER_DAY = 86_400

type Coverage =
  | { kind: 'minute'; reporting: number; sampled: number; enabled: number | null }
  | ({ kind: 'period' } & Exclude<Period['coverage'], { state: 'none' }>)

type Values = {
  egress?: number
  average?: number
  volume?: bigint
  recorded?: bigint
  sessions?: number
  shares?: number
  high?: number
  requests?: number
  errors?: number
  limited?: number
  refusals?: number
  pools?: number
  created?: number
  active?: number
}

export type Metric = keyof Values
export type Point = {
  start: number
  end?: number
  api?: Period['api']
  listener?: { counts: ConnectionRefusals; partial: boolean }
  coverage?: Coverage
  nodePeak?: { window: 'fiveSeconds' | 'heartbeat'; bps: number; capacityMbps: number }
  values: Values
}

export type Series = {
  range: 'live' | HistoryRange
  scope: 'fleet' | 'node'
  // A null slot predates instance startup. A point without relay data can still have API activity.
  points: (Point | null)[]
}

export function incomplete(coverage: Coverage) {
  if (coverage.kind === 'period') return coverage.state === 'partial'
  return coverage.sampled < coverage.reporting
    || (coverage.enabled !== null && coverage.reporting !== coverage.enabled)
}

function apiValues(api: (ApiCounts & { accounts_created: number }) | null) {
  return { requests: api?.requests, errors: api?.server_errors, limited: api?.rate_limited, created: api?.accounts_created }
}

export function liveSeries(activity: Activity, enabled: number | null): Series {
  return {
    range: 'live', scope: 'fleet',
    points: activity.minutes.map(minute => {
      if (!minute) return null
      const relay = minute.relay
      const intervals = relay?.intervals
      return {
        start: minute.first_second, end: minute.last_second,
        coverage: relay && { kind: 'minute', reporting: relay.reporting_relays, sampled: intervals?.sampled_relays ?? 0, enabled },
        values: {
          ...apiValues(minute),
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
    counts: { senders, receivers, controls, attempt_rate: attempt_rate?.count, public: ceiling?.count },
    partial: [report, attempt_rate, ceiling].some(sample => sample && sample.sampled_seconds < seconds),
  }
}

export function historyPoint({ start, coverage, relay, api }: Period, scope: Series['scope']): Point {
  const traffic = relay?.traffic
  const peak = scope === 'node' ? nodePeak(relay) : undefined
  return {
    start, nodePeak: peak, api: scope === 'fleet' ? api : undefined,
    listener: traffic?.connection_refusals && listenerCounts(traffic.connection_refusals, traffic.sampled_seconds),
    coverage: coverage.state === 'none' ? undefined : { kind: 'period', ...coverage },
    values: {
      ...apiValues(scope === 'fleet' ? api : null),
      egress: peak?.bps ?? traffic?.peak_egress_bps, average: traffic?.average_egress_bps,
      volume: traffic ? BigInt(traffic.egress_bytes) : undefined,
      sessions: relay?.peak_active_sessions, shares: relay?.peak_resident_shares,
      high: traffic?.high_load_seconds, refusals: traffic?.admission_refusals, pools: relay?.full_pool_samples ?? undefined,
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
const counters = ['requests', 'errors', 'limited', 'refusals', 'pools', 'created', 'high'] as const

function relayCoverage(observed: Point[]): 'none' | 'partial' | 'unknown' | 'collecting' | 'complete' {
  // The first minute can be collecting without any heartbeat, even in an API-only deployment.
  if (!observed.some(point => point.values.sessions !== undefined)) return 'none'
  const reports = observed.flatMap(point => point.coverage ?? [])
  if (reports.length < observed.length || reports.some(incomplete)) return 'partial'
  if (reports.some(report => report.kind === 'minute' && report.enabled === null)) return 'unknown'
  if (reports.some(report => report.kind === 'period' && report.state === 'collecting')) return 'collecting'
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
    if (!point) continue
    const { coverage, values } = point
    if (values[metric] !== undefined) samples++
    else if (coverage?.kind === 'period' && coverage.state === 'collecting' && !coverage.minutes) continue
    expected++
  }
  return { samples, expected }
}

export function summarize({ points }: Series) {
  const observed = points.filter(point => point !== null)
  const values: Totals = {}
  for (const point of observed) accumulate(values, point.values)
  const { samples: apiSamples, expected: apiPeriods } = samplesFor(observed, 'requests')
  const peakWindow = observed.find(point => point.nodePeak && point.nodePeak.bps === values.egress)?.nodePeak?.window
  return { values, peakWindow, coverage: relayCoverage(observed), observed: observed.length, apiSamples, apiPeriods }
}

export type Summary = ReturnType<typeof summarize>
export type Group = 'bandwidth' | 'load' | 'growth' | 'service'

export const incidentKeys = ['errors', 'limited', 'refusals', 'pools'] as const
export type Incident = typeof incidentKeys[number]

// Jump to the most recent peak on ties. A missing period or a measured
// zero is never an incident, even when it's the only observation.
export function incidentPeak(points: Series['points'], key: Incident) {
  let peak: Point | undefined
  for (const point of points) {
    const count = point?.values[key]
    if (!point || !count) continue
    const previous = peak?.values[key] ?? 0
    if (!peak || count > previous || (count === previous && point.start > peak.start)) peak = point
  }
  return peak
}

export function selectedIndex(points: Series['points'], start?: number) {
  const index = start === undefined ? -1 : points.findIndex(point => point?.start === start)
  return index < 0 ? points.length - 1 : index
}

const liveMetrics: Record<Group, Metric[]> = {
  bandwidth: ['egress'],
  load: ['sessions', 'shares'],
  growth: ['created'],
  service: ['requests', 'errors', 'limited', 'refusals'],
}

const nodeMetrics: Record<Group, Metric[]> = {
  bandwidth: ['egress', 'average', 'volume'],
  load: ['sessions', 'shares', 'high'],
  growth: [],
  service: ['refusals', 'pools'],
}

const hourlyMetrics: Record<Group, Metric[]> = {
  ...nodeMetrics,
  growth: liveMetrics.growth,
  service: [...liveMetrics.service, 'pools'],
}

const dailyMetrics: Record<Group, Metric[]> = {
  ...hourlyMetrics,
  bandwidth: [...hourlyMetrics.bandwidth, 'recorded'],
  growth: ['created', 'active'],
}

export function metrics({ range, scope }: Series, group: Group): readonly Metric[] {
  if (scope === 'node') return nodeMetrics[group]
  if (range === 'live') return liveMetrics[group]
  return range === 'days' ? dailyMetrics[group] : hourlyMetrics[group]
}
