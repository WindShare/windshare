import { useMemo, useState } from 'react'
import { Icon } from '../../ui/Icon'
import { ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { Breakdown } from '../fleet/activity-panel'
import { TrendGrid } from '../fleet/activity-trends'
import { useMonitor } from '../fleet/use-monitor'
import { networkCopy } from '../locales'
import { describeHistory } from './columns'
import type { HistoryRange, HistoryReport } from './model'
import './history.css'

interface Scope {
  api: AuthorityClient
  node?: string
}

export function History({ api, node }: Scope) {
  const t = useCopy(networkCopy)
  const [range, setRange] = useState<HistoryRange>('hours')
  return <Breakdown className="history" title={t.history} coverage={t.hours + ' · ' + t.days} summary={null}>
    <div className="history-ranges" role="group" aria-label={t.history}>
      {(['hours', 'days'] as const).map(option => <button key={option} type="button"
        aria-pressed={range === option} onClick={() => setRange(option)}>{t[option]}</button>)}
    </div>
    <HistoryChart key={range} api={api} node={node} range={range} />
  </Breakdown>
}

function HistoryChart({ api, node, range }: Scope & { range: HistoryRange }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const [report, setReport] = useState<HistoryReport>()
  const { error, refresh } = useMonitor({
    scope: node ?? 'fleet', receivedAt: null, watching: true,
    read: signal => api.history(range, node, signal), accept: setReport,
  })
  const columns = useMemo(() => report && describeHistory(report, range, !node, locale), [report, range, node, locale])
  if (!report || !columns) return error ? <ReadError error={error} retry={refresh} />
    : <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>
  const empty = !report.periods.some(p => p.relay || p.api) && !report.daily_relay_usage?.length
  return <>
    <ReadError error={error} retry={refresh} />
    {empty ? <small role="status">{t.historyEmpty}</small> : <>
      <TrendGrid columns={columns} title={t.history} interval={range === 'hours' ? t.hourly : t.daily} />
      <small>{node ? t.nodeScope : t.fleetScope} {t.historyLegend}</small>
    </>}
    {!node && range === 'days' && !report.daily_relay_usage && <small>{t.usageUnavailable}</small>}
  </>
}
