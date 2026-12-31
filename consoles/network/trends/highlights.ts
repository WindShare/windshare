import { SECONDS_PER_MINUTE } from '../duration.ts'
import type { ConnectionRefusals } from '../model'
import { incidentKeys } from './incidents.ts'
import type { HeartbeatGap, Service } from './model'
import type { Column, Sort } from './ranking'
import { summarize, type Group, type Point, type Series } from './series.ts'

const highlightKeys = [...incidentKeys, 'high'] as const
type Metric = typeof highlightKeys[number]

const destinations: Record<Metric, { group: Group; column: Column | null }> = {
  errors: { group: 'service', column: null },
  limited: { group: 'service', column: null },
  refusals: { group: 'service', column: 'refusals' },
  connectionRefusals: { group: 'service', column: 'connectionRefusals' },
  pools: { group: 'service', column: 'pools' },
  high: { group: 'load', column: 'high' },
}

export type IncidentSource = { service: Service } | { reason: keyof ConnectionRefusals }

type Destination = {
  peak: Point
  group: Group
  sort?: Sort
}

type GapHighlight = Destination & {
  metric: 'missing'
  isolated: boolean
  gap: { scope: 'fleet'; minutes: number; affectedNodes: number }
    | { scope: 'node'; minutes: number; longest: HeartbeatGap; totalMinutes: number }
}

export type Highlight = GapHighlight | (Destination & { metric: Metric; source?: IncidentSource })

// A badge labels the whole range. The peak's busiest source cannot
// account for other services or unclassified events in quieter hours.
function soleSource(points: Series['points'], key: Metric, peak: Point): IncidentSource | undefined {
  if (key === 'connectionRefusals') {
    const reason = peak.listener?.active[0]?.kind
    if (reason && points.every(point => !point?.values[key] ||
      (point.listener?.active.length === 1 && point.listener.active[0].kind === reason))) return { reason }
  }
  if (key === 'errors' || key === 'limited') {
    const field = key === 'errors' ? 'server_errors' : 'rate_limited'
    const service = peak.api?.services?.find(row => row[field])?.service
    if (service && points.every(point => !point?.values[key] ||
      point.api?.services?.some(row => row.service === service && row[field] === point.values[key]))) return { service }
  }
}

function affectedNodes({ coverage }: Point) {
  return coverage?.kind === 'period' && coverage.scope === 'fleet' ? coverage.affected_nodes : 0
}

// Fleet minutes count wall time with at least one missed heartbeat.
// Distinct relays describe the impact of that period and cannot be added.
function peakPeriod(points: Series['points'], key: Metric | 'gapMinutes') {
  let peak: Point | undefined
  for (const point of points) {
    const value = point?.values[key]
    if (!point || !value) continue
    if (!peak) {
      peak = point
      continue
    }
    const difference = value - peak.values[key]!
      || (key === 'gapMinutes' ? affectedNodes(point) - affectedNodes(peak) : 0)
      || point.start - peak.start
    if (difference > 0) peak = point
  }
  return peak
}

function gapHighlight({ scope, points, longestGap }: Series, totalMinutes: number): GapHighlight | undefined {
  if (scope === 'fleet') {
    const peak = peakPeriod(points, 'gapMinutes')
    if (!peak?.values.gapMinutes) return
    const affected = affectedNodes(peak)
    return {
      metric: 'missing', group: 'load', peak, sort: { column: 'gapMinutes', direction: 'descending' },
      gap: { scope, minutes: peak.values.gapMinutes, affectedNodes: affected },
      isolated: totalMinutes === 1 && affected === 1,
    }
  }
  if (!longestGap) return
  // A run can span multiple periods. Pin its start, even if that period
  // also has a longer local gap or the report is ordered newest first.
  let peak: Point | undefined
  for (const point of points) {
    if (point && point.start <= longestGap.start && (!peak || point.start > peak.start)) peak = point
  }
  if (!peak?.values.gapMinutes) return
  const minutes = (longestGap.end - longestGap.start) / SECONDS_PER_MINUTE
  return {
    metric: 'missing', group: 'load', peak, gap: { scope, minutes, longest: longestGap, totalMinutes },
    isolated: totalMinutes === 1,
  }
}

export function historyHighlights(series: Series, summary = summarize(series)): Highlight[] {
  const { range, scope, points } = series
  if (range === 'live') return []
  const highlights: Highlight[] = []
  for (const metric of highlightKeys) {
    const peak = peakPeriod(points, metric)
    if (!peak) continue
    const { group, column } = destinations[metric]
    const sort = scope === 'fleet' && column ? { column, direction: 'descending' as const } : undefined
    highlights.push({ metric, peak, group, sort, source: soleSource(points, metric, peak) })
  }
  const minutes = summary.values.gapMinutes
  const gap = minutes && gapHighlight(series, minutes)
  if (gap) {
    if (gap.isolated) highlights.push(gap)
    else highlights.unshift(gap)
  }
  return highlights
}
