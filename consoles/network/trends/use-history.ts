import { useState } from 'react'
import type { AuthorityClient } from '../api'
import { useMonitor } from '../fleet/use-monitor'
import { historyHighlights } from './highlights'
import type { HistoryRange, HistoryReport } from './model'
import { historySeries, summarize } from './series'

interface Query {
  api: Pick<AuthorityClient, 'history'>
  range: HistoryRange
  node?: string
}

function project(report: HistoryReport, { range, node }: Query) {
  const series = historySeries(report, range, node ? 'node' : 'fleet')
  const summary = summarize(series)
  const empty = !series.points.some(point => point && (point.coverage ||
    Object.values(point.values).some(value => value !== undefined)))
  return {
    series, empty, summary, highlights: historyHighlights(series, summary), capacity: report.capacity,
    reportedBatchDrops: report.reported_batch_drops,
    usageUnavailable: !node && range === 'days' && !report.daily_relay_usage,
    receivedAt: Date.now(),
  }
}

export function useHistory(query: Query, watching = true) {
  const { api, range, node } = query
  const scope = range + '/' + (node ?? 'fleet')
  const [sample, accept] = useState<{ scope: string; data: ReturnType<typeof project> }>()
  const data = sample?.scope === scope ? sample.data : undefined
  const { error, refresh, refreshing } = useMonitor({
    scope, watching, receivedAt: data?.receivedAt ?? null,
    read: async signal => ({ scope, data: project(await api.history(range, node, signal), query) }),
    accept,
  })
  return { data, error, refresh, refreshing }
}

export type HistoryData = ReturnType<typeof project>
export type HistoryResource = ReturnType<typeof useHistory>
