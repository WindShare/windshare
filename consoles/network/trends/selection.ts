import { affectedService, type ApiIssue } from './api-summary.ts'
import type { ComparisonState } from './comparison/ranking'
import type { Highlight } from './highlights'
import type { Activity, LastOperationError } from './model'
import { isLiveRelayTrend, selectedIndex, type Group, type Metric, type Series } from './series.ts'

export type Target =
  | { kind: 'metric'; group: Group; start?: number; comparison: ComparisonState; emphasis?: Metric }
  | { kind: 'source'; group: 'service'; start: number; issue?: ApiIssue }
  | { kind: 'refusals'; group: 'service'; start: number }

export function metric(group: Group, start?: number, emphasis?: Metric): Target {
  return { kind: 'metric', group, start, comparison: { kind: 'collapsed' }, emphasis }
}

export function service(start: number, issue?: ApiIssue): Target {
  return { kind: 'source', group: 'service', start, issue }
}

export function refusalTarget(start: number): Target {
  return { kind: 'refusals', group: 'service', start }
}

export function operationTarget(activity: Activity, { operation, service: name, at }: LastOperationError) {
  const sample = activity.minutes.find(row => row && row.first_second <= at && at <= row.last_second)
  if (!sample) return metric('service')
  return service(sample.first_second, name === 'nodes'
    ? { source: 'nodes', counter: 'server_errors', operation }
    : { source: 'client', counter: 'server_errors', service: name, operation })
}

export function highlightTarget(highlight: Highlight): Target {
  const { group, peak, sort } = highlight
  if (highlight.metric === 'errors') return service(peak.start, { source: highlight.source, counter: 'server_errors' })
  let emphasis: Metric
  if (highlight.metric === 'timeout') emphasis = highlight.timeout.scope === 'fleet' ? 'timedOutNodes' : 'timeoutSeconds'
  else emphasis = highlight.metric
  return { kind: 'metric', group, start: peak.start, emphasis,
    comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } }
}

export function changeGroup(target: Target, group: Group): Target {
  if (target.group === group) return target
  // Only a manual comparison is meaningful outside its original metric.
  if (target.kind !== 'metric' || target.comparison.kind === 'highlight') return metric(group, target.start)
  return { kind: 'metric', group, start: target.start, comparison: target.comparison }
}

// UTC sample keys survive polling. When one leaves the window, its incident
// and automatic ranking must never be attributed to the latest sample.
export function resolveTarget(target: Target, series: Series) {
  const { group } = target
  const liveService = series.range === 'live' && group === 'service'
  // A pinned relay minute stays available when switching back from live API totals.
  const start = liveService && target.kind === 'metric' ? undefined : target.start
  const index = selectedIndex(series, group, start)
  const point = series.points[index]
  const retired = start !== undefined && point?.start !== start
  const pinned = (liveService || isLiveRelayTrend(series, group)) && start !== undefined && !retired
  const issue = target.kind === 'source' && !retired ? target.issue : undefined
  const comparison: ComparisonState = target.kind !== 'metric' || (retired && target.comparison.kind === 'highlight')
    ? { kind: 'collapsed' } : target.comparison
  const focus = point?.api && issue ? affectedService(point.api, issue) : undefined
  const emphasis = retired ? undefined : selectedMetric(target, focus?.issue)
  return { index, point, focus, comparison, pinned, emphasis, start: retired ? undefined : start }
}

function selectedMetric(target: Target, issue?: ApiIssue): Metric | undefined {
  if (target.kind === 'refusals') return 'refusals'
  if (target.kind === 'metric') return target.emphasis
  if (issue) return issue.counter === 'server_errors' ? 'errors' : 'limited'
}
