import { useMemo, useRef, useState } from 'react'
import type { ApiIssue } from './api-summary'
import type { ComparisonState } from './comparison'
import type { Highlight } from './highlights'
import type { Activity, LastOperationError } from './model'
import { isLiveRelayTrend, liveRelayGroups, liveSeries, selectedIndex, type Group, type LiveRelayMetric, type Series } from './series'

export type Inspection = Highlight

type Selection =
  | { kind: 'metric'; group: Group; start?: number; comparison: ComparisonState }
  | { kind: 'source'; group: 'service'; start: number; comparison: { kind: 'collapsed' }; issue?: ApiIssue }

type Target = Selection | { kind: 'relay'; metric: LiveRelayMetric }

function initial(group: Group, start?: number): Selection {
  return { kind: 'metric', group, start, comparison: { kind: 'collapsed' } }
}

// Polls keep UTC minute keys stable. Keep the selected time while the
// sample is in range, then go back to totals when it rolls off.
function service(start: number, issue?: ApiIssue): Selection {
  return { kind: 'source', group: 'service', start, issue, comparison: { kind: 'collapsed' } }
}

export function useTrendSelection(group: Group = 'bandwidth', start?: number) {
  const [target, select] = useState<Target>(() => initial(group, start))
  // A snapshot opens the matching row, following closed minutes until an
  // explicit selection replaces the shortcut. It never pins the snapshot time.
  const emphasis = target.kind === 'relay' ? target.metric : undefined
  const selection = target.kind === 'relay' ? initial(liveRelayGroups[target.metric]) : target
  const focusFrom = useRef<Element | null>(null)

  function choose(next: Group) {
    // Manual comparisons follow the operator. A shortcut's ranking only
    // makes sense for its own metric and would obscure service details.
    if (next === selection.group) return
    select(selection.kind !== 'metric' || selection.comparison.kind === 'highlight'
      ? initial(next, selection.start) : { ...selection, group: next })
  }

  function focus(next: Target) {
    focusFrom.current = document.activeElement
    select(next)
  }

  function inspectService(start: number, issue?: ApiIssue) {
    focus(service(start, issue))
  }

  function jump(target: Inspection) {
    const { group, peak, sort } = target
    if (target.metric === 'errors') return inspectService(peak.start, { source: target.source, counter: 'server_errors' })
    focus({ kind: 'metric', group, start: peak.start, comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } })
  }

  // Never apply an expired shortcut to the newest comparison.
  function resolve(series: Series) {
    const { group } = selection
    const liveService = series.range === 'live' && group === 'service'
    // Keep the relay pin for switching back. Only an explicit API inspection
    // should replace the live service summary with a single minute.
    const start = liveService && selection.kind !== 'source' ? undefined : selection.start
    const index = selectedIndex(series, group, start)
    const point = series.points[index]
    const liveRelay = isLiveRelayTrend(series, group)
    const retired = start !== undefined && point?.start !== start
    const pinned = (liveService || liveRelay) && start !== undefined && !retired
    const resume = pinned ? () => focus(initial(group)) : undefined
    const issue = selection.kind === 'source' && !retired ? selection.issue : undefined
    const expired = selection.comparison.kind === 'highlight' && retired
    const comparison: ComparisonState = expired ? { kind: 'collapsed' } : selection.comparison
    function compare(next: ComparisonState) {
      select({ kind: 'metric', group, start: retired ? undefined : start, comparison: next })
    }
    function pin(start: number) {
      if (liveService) return select(service(start))
      const followLatest = !liveRelay && series.points.at(-1)?.start === start
      select({ kind: 'metric', group, start: followLatest ? undefined : start, comparison })
    }
    return { index, point, issue, comparison, compare, pin, resume, emphasis }
  }

  // Wait for the selected range and period to commit before moving focus.
  function reveal(target: HTMLElement | null) {
    if (!target || !focusFrom.current) return
    const source = focusFrom.current
    focusFrom.current = null
    if (document.activeElement !== source && (source.isConnected || document.activeElement !== document.body)) return
    target.focus({ preventScroll: true })
    const { top, bottom } = target.getBoundingClientRect()
    const center = emphasis || (selection.kind === 'source' && selection.issue)
    if (top < 0 || bottom > window.innerHeight) target.scrollIntoView({ block: center ? 'center' : 'start' })
  }

  function reset() {
    focusFrom.current = null
    select(initial(selection.group))
  }

  return { group: selection.group, resolve, reveal, choose, jump, reset, inspectService,
    inspectLatest: (metric: LiveRelayMetric | 'service') =>
      focus(metric === 'service' ? initial(metric) : { kind: 'relay', metric }),
  }
}

export type TrendSelection = ReturnType<typeof useTrendSelection>

export function useTrendRange<R extends Series['range']>(initial: R) {
  const [range, select] = useState<R>(initial)
  const board = useTrendSelection()

  function setRange(next: R) {
    if (range === next) return
    select(next)
    board.reset()
  }

  return { range, setRange, board }
}

export function useFleetTrends(activity: Activity, currentRelays: number | null) {
  const trends = useTrendRange<Series['range']>('live')
  const series = useMemo(() => liveSeries(activity, currentRelays), [activity, currentRelays])

  function inspectHour(target: Inspection) {
    trends.setRange('hours')
    trends.board.jump(target)
  }

  function inspectLive(metric: LiveRelayMetric | 'service') {
    trends.setRange('live')
    trends.board.inspectLatest(metric)
  }

  function inspectError({ operation, service, at }: LastOperationError) {
    const sample = activity.minutes.find(row => row && row.first_second <= at && at <= row.last_second)
    if (!sample) return inspectLive('service')
    trends.setRange('live')
    trends.board.inspectService(sample.first_second, service === 'nodes'
      ? { source: 'nodes', counter: 'server_errors', operation }
      : { source: 'client', counter: 'server_errors', service, operation })
  }

  return { ...trends, activity, series, inspectHour, inspectLive, inspectError }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>
