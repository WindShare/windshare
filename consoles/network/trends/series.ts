import type { Activity, ApiCounts } from '../model'
import type { HistoryRange, HistoryReport, Period } from './model'

export const SECONDS_PER_MINUTE = 60
const SECONDS_PER_DAY = 86_400

type Coverage =
  | { kind: 'minute'; reporting: number; sampled: number; enabled: number | null }
  | { kind: 'period'; complete: number; elapsed: number }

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
  if (coverage.kind === 'period') return coverage.complete < coverage.elapsed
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

export function historySeries(report: HistoryReport, range: HistoryRange, scope: Series['scope']): Series {
  // Accounting days can arrive in reverse order and skip dates that aren't available.
  const usage = new Map(report.daily_relay_usage?.map(day => [day.day * SECONDS_PER_DAY, day]))
  return {
    range, scope,
    points: report.periods.map(({ start, relay, api }) => {
      const day = scope === 'fleet' && range === 'days' ? usage.get(start) : undefined
      const traffic = relay?.traffic
      const peak = scope === 'node' ? nodePeak(relay) : undefined
      return {
        start, nodePeak: peak, api: scope === 'fleet' ? api : undefined,
        coverage: relay ? { kind: 'period', complete: relay.complete_minutes, elapsed: relay.elapsed_minutes } : undefined,
        values: {
          ...apiValues(scope === 'fleet' ? api : null),
          egress: peak?.bps ?? traffic?.peak_egress_bps, average: traffic?.average_egress_bps,
          volume: traffic ? BigInt(traffic.egress_bytes) : undefined,
          sessions: relay?.peak_active_sessions, shares: relay?.peak_resident_shares,
          high: traffic?.high_load_seconds, refusals: traffic?.admission_refusals, pools: relay?.full_pool_samples ?? undefined,
          recorded: day ? BigInt(day.bytes) : undefined, active: day?.accounts,
        },
      }
    }),
  }
}

const peaks = ['egress', 'sessions', 'shares'] as const
const counters = ['requests', 'errors', 'limited', 'refusals', 'pools', 'created', 'high'] as const

function relayCoverage(observed: Point[]): 'none' | 'partial' | 'unknown' | 'complete' {
  const reports = observed.flatMap(point => point.coverage ?? [])
  if (!reports.length) return 'none'
  if (reports.length < observed.length || reports.some(incomplete)) return 'partial'
  if (reports.some(report => report.kind === 'minute' && report.enabled === null)) return 'unknown'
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

export function summarize({ points }: Series) {
  const observed = points.filter(point => point !== null)
  const values: Totals = {}
  for (const point of observed) accumulate(values, point.values)
  const apiSamples = observed.filter(point => point.values.requests !== undefined).length
  const peakWindow = observed.find(point => point.nodePeak && point.nodePeak.bps === values.egress)?.nodePeak?.window
  return { values, peakWindow, coverage: relayCoverage(observed), observed: observed.length, apiSamples }
}

export type Summary = ReturnType<typeof summarize>
export type Group = 'bandwidth' | 'load' | 'growth' | 'service'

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
