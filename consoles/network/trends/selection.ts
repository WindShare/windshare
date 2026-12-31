import { useRef, useState } from 'react'
import type { ApiSource } from './api-traffic'
import type { ComparisonState } from './comparison'
import type { Highlight } from './highlights'
import type { ObservationGap } from './collection/observation'
import type { GapKind } from './model'
import { selectedIndex, type Group, type Series } from './series'

export type Inspection = Highlight | ObservationGap

type Selection =
  | { kind: 'metric'; group: Group; start?: number; comparison: ComparisonState }
  | { kind: 'source'; group: 'service'; start: number; comparison: { kind: 'collapsed' }; source: ApiSource }
  | { kind: 'gap'; group: 'load'; start: number; comparison: ComparisonState; reason: GapKind; since: number }

function initial(group: Group, start?: number): Selection {
  return { kind: 'metric', group, start, comparison: { kind: 'collapsed' } }
}

export function useTrendSelection(group: Group = 'bandwidth', start?: number) {
  const [selection, select] = useState(() => initial(group, start))
  const focusFrom = useRef<Element | null>(null)

  function choose(next: Group) {
    // Manual comparisons follow the operator. A shortcut's ranking only
    // makes sense for its own metric and would obscure service details.
    if (next === selection.group) return
    select(selection.kind !== 'metric' || selection.comparison.kind === 'highlight'
      ? initial(next, selection.start) : { ...selection, group: next })
  }

  function focus(next: Selection) {
    focusFrom.current = document.activeElement
    select(next)
  }

  function inspectSource(source: ApiSource, start: number) {
    focus({ kind: 'source', group: 'service', start, comparison: { kind: 'collapsed' }, source })
  }

  function jump(target: Inspection) {
    if ('span' in target) {
      return focus({ kind: 'gap', group: 'load', start: target.startPeriod, reason: target.kind, since: target.span.start,
        comparison: { kind: 'highlight', sort: { column: 'sessions', direction: 'descending' } } })
    }
    const { group, peak, sort } = target
    if (target.metric === 'errors') return inspectSource(target.source, peak.start)
    focus({ kind: 'metric', group, start: peak.start, comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } })
  }

  // Polls can extend a gap, replace the longest one, or retire the pinned
  // period. Never apply an expired shortcut to the newest comparison.
  function resolve(series: Series) {
    const { group, start } = selection
    const checked = selectedIndex(series.points, start)
    const point = series.points[checked]
    const retired = start !== undefined && point?.start !== start
    const source = selection.kind === 'source' && !retired ? selection.source : undefined
    const gap = selection.kind === 'gap' && !retired
      ? series.gaps?.find(item => item.kind === selection.reason && item.span.start === selection.since)
      : undefined
    const expired = selection.kind === 'gap' ? !gap : selection.comparison.kind === 'highlight' && retired
    const comparison: ComparisonState = expired ? { kind: 'collapsed' } : selection.comparison
    function compare(next: ComparisonState) {
      select(selection.kind === 'gap' && gap ? { ...selection, comparison: next }
        : { kind: 'metric', group, start: retired ? undefined : start, comparison: next })
    }
    function pin(start?: number) {
      select({ kind: 'metric', group, start, comparison })
    }
    return { checked, point, source, gap, comparison, compare, pin }
  }

  // Wait for the selected range and period to commit before moving focus.
  function reveal(target: HTMLElement | null) {
    if (!target || !focusFrom.current) return
    const source = focusFrom.current
    focusFrom.current = null
    if (document.activeElement !== source) return
    target.focus({ preventScroll: true })
    const { top, bottom } = target.getBoundingClientRect()
    if (top < 0 || bottom > window.innerHeight) target.scrollIntoView({ block: selection.kind === 'source' ? 'center' : 'start' })
  }

  function reset() {
    focusFrom.current = null
    select(initial(selection.group))
  }

  return { group: selection.group, resolve, reveal, choose, jump, reset, inspectSource,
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

export function useFleetTrends() {
  const trends = useTrendRange<Series['range']>('live')

  function inspectHour(target: Inspection) {
    trends.setRange('hours')
    trends.board.jump(target)
  }

  function inspectApi() {
    trends.setRange('live')
    trends.board.inspectLatest('service')
  }

  return { ...trends, inspectHour, inspectApi }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>
