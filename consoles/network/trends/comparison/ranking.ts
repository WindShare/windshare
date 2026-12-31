import { relayIncidents } from '../incidents.ts'
import type { Point } from '../series'

export const columns = ['timeoutSeconds', 'utilization', 'high', 'volume', 'sessions', ...relayIncidents] as const
export type Column = typeof columns[number]
export type Sort = { column: Column; direction: 'ascending' | 'descending' }
export type ComparisonState =
  | { kind: 'collapsed' | 'expanded'; sort?: Sort }
  | { kind: 'highlight'; sort: Sort }

export function hasIncident(column: Column, point: Point) {
  if (column === 'timeoutSeconds') return !!point.values.timeoutSeconds
  return relayIncidents.some(key => column === key && !!point.values[key])
}

function amount(point: Point, column: Column) {
  if (column !== 'utilization') return point.values[column]
  const peak = point.nodePeak
  return peak?.capacityMbps ? peak.bps / peak.capacityMbps : undefined
}

// Missing observations always follow measured zeroes. Keep byte counters
// as bigint so that adjacent large totals don't collapse into a tie.
export function rank(a: Point, b: Point, { column, direction }: Sort) {
  const left = amount(a, column)
  const right = amount(b, column)
  if (left === right) return 0
  if (left === undefined) return 1
  if (right === undefined) return -1
  const ascending = left < right ? -1 : 1
  return direction === 'ascending' ? ascending : -ascending
}
