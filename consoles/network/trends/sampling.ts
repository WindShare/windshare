import type { RelayIncident } from './incidents'
import type { CollectionMinutes } from './model'
import { liveRelayGroups, type Group, type LiveRelayMetric, type Metric, type Point, type Series } from './series.ts'

type Source = 'heartbeat' | 'traffic'

// An open minute can contain incidents before all relays have had time to report.
export function missingClosedMinutes(minutes: readonly unknown[]) {
  return minutes.some((minute, index) => minute === null && index < minutes.length - 1)
}

export function collectionGap(minutes?: CollectionMinutes) {
  return !!minutes && minutes.collected < minutes.expected
}

export function relayGap(coverage: Point['coverage'], source: Source) {
  if (!coverage || coverage.kind === 'openMinute') return false
  if (coverage.kind === 'period') {
    const samples = source === 'traffic' ? coverage.sampled_minutes : coverage.heartbeat_minutes
    return samples < coverage.observed_minutes
  }
  return (coverage.enabled !== null && coverage.reporting !== coverage.enabled)
    || (source === 'traffic' && coverage.sampled < coverage.reporting)
}

export function unknownTimeout({ coverage }: Point) {
  if (coverage?.kind !== 'period' || !coverage.observed_minutes) return false
  return coverage.scope === 'fleet' ? coverage.timed_out_nodes === null : coverage.timeout_seconds === null
}

function missingListener(point: Point) {
  return !point.listener || point.listener.partial
}

export type PreviewMetric = 'created' | 'requests' | LiveRelayMetric | RelayIncident

export function partialMetric(point: Point, metric: PreviewMetric) {
  if (collectionGap(point.observation)) return true
  switch (metric) {
    case 'created':
    case 'requests': return false
    case 'sessions':
    case 'shares':
    case 'pools': return relayGap(point.coverage, 'heartbeat')
    case 'connectionRefusals': return missingListener(point) || relayGap(point.coverage, 'traffic')
    default: return relayGap(point.coverage, 'traffic')
  }
}

// The latest node snapshot spans minute boundaries. Plotting the open slot
// beside it would imply a drop every time the first relay checks in.
export function previewSamples({ range, points }: Series, metric: PreviewMetric) {
  const slots = range === 'live' && metric in liveRelayGroups ? points.slice(0, -1) : points
  const samples = slots.map(point => {
    const value = point?.values[metric]
    if (!point || value === undefined) return null
    return { value, partial: partialMetric(point, metric) }
  })
  const observed = samples.filter(sample => sample !== null)
  if (observed.length) return { kind: 'sampled', metric, samples, peak: Math.max(...observed.map(sample => sample.value)) } as const
  if (points.at(-1)?.values[metric] !== undefined) return { kind: 'collecting' } as const
  return { kind: 'empty' } as const
}

// Live load consists of gauges. Historical load also includes high-load
// duration, which requires an interval between two comparable heartbeats.
export function groupRelayGap(coverage: Point['coverage'], group: Group) {
  if (group === 'growth') return false
  return relayGap(coverage, group === 'load' && coverage?.kind !== 'period' ? 'heartbeat' : 'traffic')
}

export function partialGroup(point: Point, group: Group) {
  const { observation, coverage } = point
  if (collectionGap(observation) || groupRelayGap(coverage, group)) return true
  if (group === 'load') return unknownTimeout(point)
  return group === 'service' && coverage?.kind === 'period' && coverage.observed_minutes > 0
    && (missingListener(point) || point.values.pools === undefined)
}

export function trendCoverage(series: Series, group: Group) {
  const { range, points } = series
  const observed = points.filter(point => point !== null)
  const hasRelay = observed.some(point => point.values.sessions !== undefined)
  if (range === 'live' && !hasRelay && group !== 'growth') return 'none'
  if (missingClosedMinutes(points) || observed.some(point => partialGroup(point, group))) return 'partial'
  if (group === 'growth') return 'complete'
  if (!hasRelay) return 'none'
  if (range === 'live') {
    const closed = observed.flatMap(point => point.coverage?.kind === 'closedMinute' ? point.coverage : [])
    if (!closed.length) return 'collecting'
    if (closed.some(report => !report.reporting)) return 'partial'
    if (closed.some(report => report.enabled === null)) return 'unknown'
  } else if (observed.some(({ coverage }) => coverage?.kind === 'period' && !coverage.observed_minutes)) {
    return 'collecting'
  }
  return 'complete'
}

type IncidentGap = 'collection' | 'api' | 'traffic' | 'timeout' | 'pools' | 'listener'

function collectGaps(point: Point, gaps: Set<IncidentGap>) {
  const { observation, coverage, values } = point
  if (!observation || collectionGap(observation)) gaps.add('collection')
  if (observation?.expected && (values.errors === undefined || values.limited === undefined)) gaps.add('api')
  if (coverage?.kind !== 'period') {
    if (values.sessions !== undefined) gaps.add('traffic')
    return
  }
  // Empty rosters owe no relay counters. An open minute can still supply positive evidence.
  if (!coverage.observed_minutes) return
  if (unknownTimeout(point)) gaps.add('timeout')
  if (relayGap(coverage, 'traffic') || values.high === undefined || values.refusals === undefined) gaps.add('traffic')
  if (values.pools === undefined) gaps.add('pools')
  if (missingListener(point)) gaps.add('listener')
}

export function incidentCoverage(points: Series['points']) {
  const gaps = new Set<IncidentGap>()
  const observed = points.filter(point => point !== null)
  if (!observed.some(({ values }) => values.requests !== undefined || values.sessions !== undefined || values.timeoutSeconds || values.timedOutNodes)) {
    return { status: 'empty', gaps } as const
  }
  for (const point of observed) collectGaps(point, gaps)
  if (!gaps.size && !observed.some(point => point.observation?.collected)) return { status: 'collecting', gaps } as const
  const status = gaps.size ? 'partial' : 'complete'
  return { status, gaps } as const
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
