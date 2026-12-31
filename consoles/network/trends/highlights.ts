import type { ConnectionRefusals } from '../model'
import type { ApiSource } from './api-traffic'
import { relayIncidents } from './incidents.ts'
import type { ApiCounts, Service } from './model'
import type { Column, Sort } from './ranking'
import { summarize, type Group, type Point, type Series } from './series.ts'

const highlightKeys = [...relayIncidents, 'high'] as const
type Metric = typeof highlightKeys[number]

const destinations: Record<Metric, { group: Group; column: Column }> = {
  refusals: { group: 'service', column: 'refusals' },
  connectionRefusals: { group: 'service', column: 'connectionRefusals' },
  pools: { group: 'service', column: 'pools' },
  high: { group: 'load', column: 'high' },
}

type Destination = {
  peak: Point
  group: Group
  sort?: Sort
}

type TimeoutHighlight = Destination & {
  metric: 'timeout'
  timeout: { scope: 'fleet'; affectedNodes: number } | { scope: 'node'; seconds: number }
}

type ApiHighlight = Destination & {
  metric: 'errors'
  source: ApiSource
  rangeCounts: ApiCounts
  peakCounts: ApiCounts
  service?: Service
}

export type Highlight = TimeoutHighlight | ApiHighlight | (Destination & { metric: Metric; reason?: keyof ConnectionRefusals })

function soleRefusalReason(points: Series['points'], peak: Point) {
  const reason = peak.listener?.active[0]?.kind
  if (reason && points.every(point => !point?.values.connectionRefusals ||
    (point.listener?.active.length === 1 && point.listener.active[0].kind === reason))) return reason
}

export function peakPeriod(points: Series['points'], key: Metric | 'timeoutSeconds' | 'timedOutNodes') {
  let peak: Point | undefined
  for (const point of points) {
    const value = point?.values[key]
    if (!point || !value) continue
    if (!peak) {
      peak = point
      continue
    }
    const difference = value - peak.values[key]!
      || point.start - peak.start
    if (difference > 0) peak = point
  }
  return peak
}

function timeoutHighlight({ scope, points }: Series): TimeoutHighlight | undefined {
  const peak = peakPeriod(points, scope === 'fleet' ? 'timedOutNodes' : 'timeoutSeconds')
  if (!peak) return
  if (scope === 'fleet') return {
    metric: 'timeout', group: 'load', peak, sort: { column: 'timeoutSeconds', direction: 'descending' },
    timeout: { scope, affectedNodes: peak.values.timedOutNodes! },
  }
  return { metric: 'timeout', group: 'load', peak, timeout: { scope, seconds: peak.values.timeoutSeconds! } }
}

export function historyHighlights(series: Series, summary = summarize(series)): Highlight[] {
  const { range, scope, points } = series
  if (range === 'live') return []
  const { api } = summary
  const highlights: Highlight[] = api ? api.errors.map(({ peak, source, counts }) => ({
    metric: 'errors', group: 'service', peak, source, peakCounts: counts, rangeCounts: api.totals[source],
    service: source === 'client' ? api.clientErrorOrigin : undefined,
  })) : []
  const timeout = timeoutHighlight(series)
  if (timeout) highlights.push(timeout)
  for (const metric of highlightKeys) {
    const peak = peakPeriod(points, metric)
    if (!peak) continue
    const { group, column } = destinations[metric]
    const sort = scope === 'fleet' ? { column, direction: 'descending' as const } : undefined
    const reason = metric === 'connectionRefusals' ? soleRefusalReason(points, peak) : undefined
    highlights.push({ metric, peak, group, sort, reason })
  }
  return highlights
}
