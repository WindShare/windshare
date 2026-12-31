import { useRef, useState } from 'react'
import type { ComparisonState } from './comparison'
import type { Highlight } from './highlights'
import type { Group, Series } from './series'

type Selection = {
  group: Group
  start?: number
  comparison: ComparisonState
}

function initial(group: Group, start?: number): Selection {
  return { group, start, comparison: { kind: 'collapsed' } }
}

export function useTrendSelection(group: Group = 'bandwidth', start?: number) {
  const [selection, select] = useState(() => initial(group, start))
  const focusFrom = useRef<Element | null>(null)

  function choose(next: Group) {
    // Manual comparisons follow the operator. A shortcut's ranking only
    // makes sense for its own metric and would obscure service details.
    if (next === selection.group) return
    select(selection.comparison.kind === 'highlight'
      ? initial(next, selection.start) : { ...selection, group: next })
  }

  function focus(next: Selection) {
    focusFrom.current = document.activeElement
    select(next)
  }

  function jump({ group, peak, sort }: Highlight) {
    focus({ group, start: peak.start, comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } })
  }

  // Wait for the selected range and period to commit before moving focus.
  function reveal(target: HTMLDivElement | null) {
    if (!target || !focusFrom.current) return
    const source = focusFrom.current
    focusFrom.current = null
    if (document.activeElement !== source) return
    target.focus({ preventScroll: true })
    const { top, bottom } = target.getBoundingClientRect()
    if (top < 0 || bottom > window.innerHeight) target.scrollIntoView({ block: 'start' })
  }

  function reset() {
    focusFrom.current = null
    select(initial(selection.group))
  }

  return { ...selection, reveal, choose, jump, reset,
    inspectLatest: (group: Group) => focus(initial(group)),
    pin: (start: number | undefined, comparison: ComparisonState) => select({ ...selection, start, comparison }),
    compare: (comparison: ComparisonState) => select({ ...selection, comparison }),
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

  function inspectHour(highlight: Highlight) {
    trends.setRange('hours')
    trends.board.jump(highlight)
  }

  function inspectApi() {
    trends.setRange('live')
    trends.board.inspectLatest('service')
  }

  return { ...trends, inspectHour, inspectApi }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>
