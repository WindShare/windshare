import type { ConnectionRefusals } from '../model'
import { incidentKeys } from './incidents.ts'
import type { Service } from './model'
import type { Column, Sort } from './ranking'
import type { Group, Point, Series } from './series'

const highlightKeys = ['missing', ...incidentKeys, 'high'] as const
type Metric = typeof highlightKeys[number]

const destinations: Record<Metric, { group: Group; column: Column | null }> = {
  missing: { group: 'load', column: 'gapMinutes' },
  errors: { group: 'service', column: null },
  limited: { group: 'service', column: null },
  refusals: { group: 'service', column: 'refusals' },
  connectionRefusals: { group: 'service', column: 'connectionRefusals' },
  pools: { group: 'service', column: 'pools' },
  high: { group: 'load', column: 'high' },
}

export interface Highlight {
  metric: Metric
  peak: Point
  source?: { service: Service } | { reason: keyof ConnectionRefusals }
  group: Group
  sort?: Sort
}

// A badge labels the whole range. The peak's busiest source cannot
// account for other services or unclassified events in quieter hours.
function soleSource(points: Series['points'], key: Metric, peak: Point): Highlight['source'] {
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

export function affectedNodes({ coverage }: Point) {
  return coverage?.kind === 'period' && coverage.scope === 'fleet' ? coverage.affected_nodes : 0
}

// Distinct affected nodes are meaningful only within one period. Prefer
// the latest peak on ties, independently of the report's display order.
function peakPeriod(points: Series['points'], key: Metric) {
  let peak: Point | undefined
  let maximum = 0
  for (const point of points) {
    if (!point) continue
    const value = key === 'missing' ? affectedNodes(point) : point.values[key]
    if (!value) continue
    if (value > maximum || (value === maximum && peak && point.start > peak.start)) {
      peak = point
      maximum = value
    }
  }
  return peak
}

export function historyHighlights({ range, scope, points }: Series): Highlight[] {
  if (range === 'live') return []
  const highlights: Highlight[] = []
  for (const metric of highlightKeys) {
    const peak = peakPeriod(points, metric)
    if (!peak) continue
    const { group, column } = destinations[metric]
    const sort = scope === 'fleet' && column ? { column, direction: 'descending' as const } : undefined
    highlights.push({ metric, peak, group, sort, source: soleSource(points, metric, peak) })
  }
  return highlights
}
