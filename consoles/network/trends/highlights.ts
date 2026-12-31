import type { Column, Sort } from './ranking'
import type { Group, Point, Series } from './series'

export const incidentKeys = ['errors', 'limited', 'refusals', 'pools'] as const
export type Incident = typeof incidentKeys[number]
const highlightKeys = [...incidentKeys, 'high'] as const
type Metric = typeof highlightKeys[number]

const destinations: Record<Metric, { group: Group; column: Column | null }> = {
  errors: { group: 'service', column: null },
  limited: { group: 'service', column: null },
  refusals: { group: 'service', column: 'refusals' },
  pools: { group: 'service', column: 'pools' },
  high: { group: 'load', column: 'high' },
}

export interface Highlight {
  metric: Metric
  peak: Point
  group: Group
  sort?: Sort
}

// A gap or a measured zero offers nothing to investigate. Prefer the most
// recent UTC period on ties, independently of the report's display order.
function peakPeriod(points: Series['points'], key: Metric) {
  let peak: Point | undefined
  let maximum = 0
  for (const point of points) {
    const value = point?.values[key]
    if (!point || !value) continue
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
    highlights.push({ metric, peak, group, sort })
  }
  return highlights
}
