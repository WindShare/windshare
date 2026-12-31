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

  function jump({ group, peak, sort }: Highlight) {
    focusFrom.current = document.activeElement
    select({ group, start: peak.start, comparison: sort ? { kind: 'highlight', sort } : { kind: 'collapsed' } })
  }

  // History may still be loading when a shortcut is pressed. Reveal its
  // chart on commit, unless the operator has since focused something else.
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
  const panel = useRef<HTMLElement>(null)

  function inspectDay(highlight: Highlight) {
    // Pin the sampled UTC day even if the history read crosses midnight.
    // Recomputing the peak across all 30 days could lead to a different incident.
    panel.current?.focus()
    trends.setRange('days')
    trends.board.jump(highlight)
  }

  return { ...trends, panel, inspectDay }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>
