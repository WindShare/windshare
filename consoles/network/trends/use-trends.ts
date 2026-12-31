import { useState } from 'react'
import type { ApiIssue } from './api-summary'
import type { ComparisonState } from './comparison/ranking'
import type { Highlight } from './highlights'
import { changeGroup, highlightTarget, metric, refusalTarget, resolveTarget, service, type Target } from './selection'
import { isLiveRelayTrend, type Group, type Series } from './series'

export function useTrendRange<R extends Series['range']>(initialRange: R, initialGroup: Group = 'bandwidth', start?: number) {
  const [{ range, target }, show] = useState(() => ({ range: initialRange, target: metric(initialGroup, start) }))
  const { group } = target

  function select(target: Target) {
    show({ range, target })
  }

  function setRange(next: R) {
    if (range !== next) show({ range: next, target: metric(group) })
  }

  function resolve(series: Series) {
    const selected = resolveTarget(target, series)
    const resume = selected.pinned ? () => select(metric(group)) : undefined
    function compare(comparison: ComparisonState) {
      select({ kind: 'metric', group, start: selected.start, comparison })
    }
    function pin(start: number) {
      if (series.range === 'live' && group === 'service') return select(service(start))
      const followLatest = !isLiveRelayTrend(series, group) && series.points.at(-1)?.start === start
      select({ kind: 'metric', group, start: followLatest ? undefined : start, comparison: selected.comparison })
    }
    return { ...selected, compare, pin, resume }
  }

  const board = {
    group, resolve,
    choose: (next: Group) => select(changeGroup(target, next)),
    jump: (highlight: Highlight) => select(highlightTarget(highlight)),
    inspectService: (start: number, issue: ApiIssue) => select(service(start, issue)),
    inspectRefusal: (start: number) => select(refusalTarget(start)),
  }
  return { range, setRange, board, show }
}

export type TrendSelection = ReturnType<typeof useTrendRange>['board']
