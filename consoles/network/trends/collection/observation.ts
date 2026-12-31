import { SECONDS_PER_DAY, SECONDS_PER_HOUR } from '../../duration.ts'
import type { GapKind, HistoryRange, HistoryReport, TimeSpan } from '../model'

export interface ObservationGap {
  kind: GapKind
  span: TimeSpan
  startPeriod: number
  endPeriod: number
  before?: number
  after?: number
}

// A gap can straddle UTC boundaries. Its edge buckets still contain
// samples, so keep them distinct from the neighboring comparison periods.
export function observationGaps({ periods, longest_gaps }: HistoryReport, range: HistoryRange): ObservationGap[] {
  if (!longest_gaps) return []
  const width = range === 'hours' ? SECONDS_PER_HOUR : SECONDS_PER_DAY
  const coverage = new Map(periods.map(point => [point.start, point.coverage]))
  const gaps: ObservationGap[] = []
  for (const kind of ['lost', 'unknown'] as const) {
    const span = longest_gaps[kind]
    if (!span) continue
    const startPeriod = Math.floor(span.start / width) * width
    const anchor = coverage.get(startPeriod)
    if (anchor?.scope !== 'fleet' || !anchor.collection[kind]) continue
    const before = startPeriod - width
    const after = Math.ceil(span.end / width) * width
    gaps.push({
      kind, span, startPeriod, endPeriod: after - width,
      before: coverage.get(before)?.collection.collected ? before : undefined,
      after: coverage.get(after)?.collection.collected ? after : undefined,
    })
  }
  return gaps
}
