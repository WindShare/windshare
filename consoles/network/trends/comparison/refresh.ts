import type { Point, Series } from '../series'

// A late sample can complete an earlier period's timeout history. Refresh the
// comparison once at that boundary, without polling every sparse past period.
export function comparisonRefresh(points: Series['points'], point: Point) {
  const { start, observation } = point
  if (points.at(-1)?.start === start) return { key: start + '/current', poll: true }
  const settled = (observation && observation.collected === observation.expected)
    || points.some(p => p && p.start > start && p.observation?.collected)
  return { key: start + (settled ? '/closed' : '/awaitingSample'), poll: false }
}
