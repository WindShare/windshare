import { useMemo, useRef, useState } from 'react'
import type { ApiIssue } from './api-summary'
import type { ComparisonState } from './comparison'
import type { Highlight } from './highlights'
import type { ObservationGap } from './collection/observation'
import type { Activity, GapKind, LastOperationError } from './model'
import { liveSeries, selectedIndex, type Group, type Series } from './series'

export type Inspection = Highlight | ObservationGap

type Selection =
  | { kind: 'metric'; group: Group; start?: number; comparison: ComparisonState }
  | { kind: 'minute'; group: 'service'; start: number; snapshot: Series; issue?: ApiIssue; comparison: { kind: 'collapsed' } }
  | { kind: 'source'; group: 'service'; start: number; comparison: { kind: 'collapsed' }; issue: ApiIssue }
  | { kind: 'gap'; group: 'load'; start: number; comparison: ComparisonState; reason: GapKind; since: number }

function initial(group: Group, start?: number): Selection {
  return { kind: 'metric', group, start, comparison: { kind: 'collapsed' } }
}

// A live poll re-partitions every minute, even with one second of jitter.
// Keep just the inspected chart and its rows together until the operator leaves it.
function minute(snapshot: Series, start: number, issue?: ApiIssue): Selection {
  return { kind: 'minute', group: 'service', snapshot, start, issue, comparison: { kind: 'collapsed' } }
}

export function useTrendSelection(group: Group = 'bandwidth', start?: number) {
  const [selection, select] = useState(() => initial(group, start))
  const focusFrom = useRef<Element | null>(null)

  function choose(next: Group) {
    // Manual comparisons follow the operator. A shortcut's ranking only
    // makes sense for its own metric and would obscure service details.
    if (next === selection.group) return
    if (selection.kind === 'minute') return select(initial(next))
    select(selection.kind !== 'metric' || selection.comparison.kind === 'highlight'
      ? initial(next, selection.start) : { ...selection, group: next })
  }

  function focus(next: Selection) {
    focusFrom.current = document.activeElement
    select(next)
  }

  function inspectSource(start: number, issue: ApiIssue) {
    focus({ kind: 'source', group: 'service', start, comparison: { kind: 'collapsed' }, issue })
  }

  function inspectMinute(snapshot: Series, start: number, issue?: ApiIssue) {
    focus(minute(snapshot, start, issue))
  }

  function jump(target: Inspection) {
    if ('span' in target) {
      return focus({ kind: 'gap', group: 'load', start: target.startPeriod, reason: target.kind, since: target.span.start,
        comparison: { kind: 'highlight', sort: { column: 'sessions', direction: 'descending' } } })
    }
    const { group, peak, sort } = target
    if (target.metric === 'errors') return inspectSource(peak.start, { source: target.source, counter: 'server_errors' })
    focus({ kind: 'metric', group, start: peak.start, comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } })
  }

  // Polls can extend a gap, replace the longest one, or retire the pinned
  // period. Never apply an expired shortcut to the newest comparison.
  function resolve(latest: Series) {
    const pinned = selection.kind === 'minute'
    const series = pinned ? selection.snapshot : latest
    const { group, start } = selection
    const index = selectedIndex(series.points, start)
    const point = series.points[index]
    const liveService = series.range === 'live' && group === 'service'
    const checked = liveService && !pinned ? undefined : index
    const retired = start !== undefined && point?.start !== start
    const issue = (selection.kind === 'source' || pinned) && !retired ? selection.issue : undefined
    const gap = selection.kind === 'gap' && !retired
      ? series.gaps?.find(item => item.kind === selection.reason && item.span.start === selection.since)
      : undefined
    const expired = selection.kind === 'gap' ? !gap : selection.comparison.kind === 'highlight' && retired
    const comparison: ComparisonState = expired ? { kind: 'collapsed' } : selection.comparison
    function compare(next: ComparisonState) {
      select(selection.kind === 'gap' && gap ? { ...selection, comparison: next }
        : { kind: 'metric', group, start: retired ? undefined : start, comparison: next })
    }
    function pin(start: number) {
      if (liveService) return select(minute(series, start))
      const followLatest = series.points.at(-1)?.start === start
      select({ kind: 'metric', group, start: followLatest ? undefined : start, comparison })
    }
    const inspectLive = (start: number, issue?: ApiIssue) => inspectMinute(latest, start, issue)
    return { series, pinned, checked, point, issue, gap, comparison, compare, pin,
      inspectMinute: inspectLive, inspectSource: liveService ? inspectLive : inspectSource,
    }
  }

  // Wait for the selected range and period to commit before moving focus.
  function reveal(target: HTMLElement | null) {
    if (!target || !focusFrom.current) return
    const source = focusFrom.current
    focusFrom.current = null
    if (document.activeElement !== source && (source.isConnected || document.activeElement !== document.body)) return
    target.focus({ preventScroll: true })
    const { top, bottom } = target.getBoundingClientRect()
    if (top < 0 || bottom > window.innerHeight) target.scrollIntoView({ block: 'issue' in selection && selection.issue ? 'center' : 'start' })
  }

  function reset() {
    focusFrom.current = null
    select(initial(selection.group))
  }

  return { group: selection.group, resolve, reveal, choose, jump, reset, inspectMinute,
    inspectLatest: (group: Group) => focus(initial(group)),
    selectGapPeriod: (start: number) => {
      if (selection.kind === 'gap') select({ ...selection, start })
    },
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

  function inspectApi() {
    trends.setRange('live')
    trends.board.inspectLatest('service')
  }

  function inspectError({ operation, service, at }: LastOperationError) {
    const sample = activity.minutes.find(row => row && row.first_second <= at && at <= row.last_second)
    if (!sample) return inspectApi()
    trends.setRange('live')
    trends.board.inspectMinute(series, sample.first_second, service === 'nodes'
      ? { source: 'nodes', counter: 'server_errors', operation }
      : { source: 'client', counter: 'server_errors', service, operation })
  }

  return { ...trends, activity, series, inspectHour, inspectApi, inspectError }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>
