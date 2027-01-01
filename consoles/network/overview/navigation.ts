import { useMemo } from 'react'
import type { AuthorityClient } from '../api'
import { useListNavigation } from '../navigation/list-navigation'
import { trendsFragment } from '../navigation/routes'
import type { Highlight } from '../trends/highlights'
import type { Activity, LastOperationError } from '../trends/model'
import { highlightTarget, metric, operationTarget, refusalTarget, type Target } from '../trends/selection'
import { liveRelayGroups, liveSeries, type LiveRelayMetric, type Series } from '../trends/series'
import { useTrendRange } from '../trends/use-trends'
import { useHistory } from '../trends/use-history'

export type DailyMetric = 'volume' | 'egress' | 'created' | 'active'

const DEFAULT_TREND_RANGE = 'hours'

export function useMonitoring(api: AuthorityClient, page: 'overview' | 'trends' | undefined) {
  const { show, ...trends } = useTrendRange<Series['range']>(DEFAULT_TREND_RANGE)
  // A short round trip should reuse the sample and its deadline. Only the
  // visible range polls or joins a manual refresh alongside the live snapshot.
  const analyzing = page === 'trends'
  const visible = analyzing ? trends.range : page && 'hours'
  const hours = useHistory({ api, range: 'hours' }, visible === 'hours')
  const days = useHistory({ api, range: 'days' }, visible === 'days')
  const history = { hours, days }
  const activeHistory = visible && visible !== 'live' ? history[visible] : undefined
  return { analyzing, trends, show, history, activeHistory }
}

export type Monitoring = ReturnType<typeof useMonitoring>

export function useFleetTrends({ analyzing, trends, show }: Monitoring, activity: Activity, currentRelays: number | null) {
  const { visitedList, leaving, back } = useListNavigation(!analyzing)
  const series = useMemo(() => liveSeries(activity, currentRelays), [activity, currentRelays])

  // The route owns browser history. Within a visit, changing a range, pin
  // or ranking stays one step away from the overview.
  function open(range: Series['range'], target: Target) {
    leaving()
    show({ range, target })
    location.hash = trendsFragment
  }
  const shortcuts = {
    activity, series,
    inspectLive: (key: LiveRelayMetric | 'service') =>
      open('live', key === 'service' ? metric('service') : metric(liveRelayGroups[key], undefined, key)),
    inspectRefusal: (start: number) => open('live', refusalTarget(start)),
    inspectError: (error: LastOperationError) => open('live', operationTarget(activity, error)),
    inspectHour: (highlight: Highlight) => open('hours', highlightTarget(highlight)),
    inspectDay: (start: number, key: DailyMetric) =>
      open('days', metric(key === 'volume' || key === 'egress' ? 'bandwidth' : 'growth', start, key)),
    details: () => open(DEFAULT_TREND_RANGE, metric('bandwidth')),
  }
  return { visitedList, shortcuts, trends: { ...trends, activity, series, back: () => back('#overview') } }
}

export type FleetTrendNavigation = ReturnType<typeof useFleetTrends>['shortcuts']
