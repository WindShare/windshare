import { useCopy, useLocale } from '../../ui/use-locale'
import { rankedRefusals } from '../fleet/health'
import { RefusalBreakdown } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { Activity, ApiCounts, Service } from '../model'
import type { ApiPeriod } from './model'
import type { Point } from './series'

export function ListenerCounts({ point, time }: { point: Point; time: string }) {
  const t = useCopy(networkCopy)
  const { listener } = point
  if (!listener && !point.values.refusals) return null
  return <div className="trend-refusals">
    <strong>{t.connectionRefusals} · {time}</strong>
    {listener ? <RefusalBreakdown counts={rankedRefusals(listener.counts).all} /> : <small>{t.noRefusalData}</small>}
    {listener?.partial && <small>{t.partialRefusals}</small>}
  </div>
}

type Row = Activity['services'][number] | (ApiCounts & { service: Service | null })

export function ServiceTable({ report, time }: { report: Activity | ApiPeriod | null; time: string }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!report) return <small>{t.noApiSample}</small>
  const live = 'total' in report
  if (live && !report.total.requests) return <small>{t.noRequests}</small>
  if (!report.services.length) return <small>{t.noApiBreakdown}</small>

  const rows: Row[] = report.services.filter(row => row.requests > 0)
  if (!live && report.unclassified) rows.push({ ...report.unclassified, service: null })
  const labels = {
    requests: t.requests, server_errors: t.serverErrors, rate_limited: t.limited + ' (429)',
    challenges: t.challenges + ' (428)', other_4xx: t.other4xx,
  }
  function cell(key: keyof typeof labels, count: number) {
    return <td data-label={labels[key]} data-empty={!count} data-errors={key === 'server_errors' && count > 0}
      data-limited={key === 'rate_limited' && count > 0}>{count.toLocaleString(locale)}</td>
  }

  return <table className="breakdown-table activity-table">
    <caption>{t.serviceActivity} · {time}</caption>
    <thead><tr>
      <th scope="col">{t.apiGroup}</th>
      <th scope="col">{labels.requests}</th>
      <th scope="col">{labels.server_errors}</th>
      <th scope="col">{labels.rate_limited}</th>
      {live && <><th scope="col">{labels.challenges}</th><th scope="col">{labels.other_4xx}</th></>}
    </tr></thead>
    <tbody>{rows.map(row => <tr key={row.service ?? 'unclassified'}>
      <th scope="row">{row.service ? t.apiGroups[row.service] : t.unclassifiedApi}</th>
      {cell('requests', row.requests)}
      {cell('server_errors', row.server_errors)}
      {cell('rate_limited', row.rate_limited)}
      {'challenges' in row && <>{cell('challenges', row.challenges)}{cell('other_4xx', row.other_4xx)}</>}
    </tr>)}</tbody>
  </table>
}
