import { useCopy, useLocale } from '../../ui/use-locale'
import { RefusalBreakdown } from '../fleet/metrics'
import { networkCopy } from '../locales'
import { apiTraffic, clientServices, observedSources, type ApiTraffic, type TrafficCounts } from './api-traffic'
import { errorCount } from './format'
import type { Activity, ApiPeriod } from './model'
import type { Point, Series } from './series'

export function ApiRequests({ traffic }: { traffic: ApiTraffic }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  return <span className="api-sources">{observedSources(traffic).map(source => {
    const counts = traffic[source]
    const { requests, server_errors, rate_limited } = counts
    return <span className="api-requests" key={source}>
      <span>{t.apiSources[source]} <strong>{requests ? requests.toLocaleString(locale) : t.apiIdle}</strong></span>
      {server_errors > 0 && <strong className="api-errors" title={t.serverErrorScope}>
        {t.serverErrors} {errorCount(counts, locale)}
      </strong>}
      {rate_limited > 0 && <strong className="api-limited">{t.limited} {rate_limited.toLocaleString(locale)}</strong>}
    </span>
  })}</span>
}

export function HistoricalRequests({ series }: { series: Series }) {
  const t = useCopy(networkCopy)
  const reports = series.points.flatMap(point => point?.api ?? [])
  if (!reports.length || series.range === 'live') return null
  return <div className="trend-totals">
    <span>{t[series.range]}</span>
    <ApiRequests traffic={apiTraffic(reports)} />
  </div>
}

export function ListenerCounts({ point, time }: { point: Point; time: string }) {
  const t = useCopy(networkCopy)
  const { listener } = point
  if (!listener && point.values.refusals === undefined) return null
  return <div className="trend-refusals">
    <strong>{t.connectionRefusals} · {time}</strong>
    {listener ? <RefusalBreakdown counts={listener.all} /> : <small>{t.noRefusalData}</small>}
    {listener?.partial && <small>{t.partialRefusals}</small>}
  </div>
}

export function ServiceTable({ report, time }: { report: Activity | ApiPeriod | null; time: string }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!report) return <small>{t.noApiSample}</small>
  const live = 'total' in report
  if (live && !report.total.requests) return <small>{t.noRequests}</small>
  const traffic = apiTraffic(live ? report : [report])
  const clients = clientServices(report)
  const labels = {
    requests: t.requests, server_errors: t.serverErrors, rate_limited: t.limited + ' (429)',
    challenges: t.challenges + ' (428)', other_4xx: t.other4xx,
  }
  function cell(key: keyof typeof labels, count: number, text = count.toLocaleString(locale)) {
    return <td data-label={labels[key]} data-empty={key !== 'requests' && !count} data-errors={key === 'server_errors' && count > 0}
      data-limited={key === 'rate_limited' && count > 0}>
      {text}
    </td>
  }
  function row(label: string, counts: TrafficCounts, detail = false) {
    return <tr key={label} data-detail={detail}>
      <th scope="row">{label}</th>
      {cell('requests', counts.requests)}
      {cell('server_errors', counts.server_errors, errorCount(counts, locale))}
      {cell('rate_limited', counts.rate_limited)}
      {live && 'challenges' in counts && <>{cell('challenges', counts.challenges)}{cell('other_4xx', counts.other_4xx)}</>}
    </tr>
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
    {observedSources(traffic).map(source => <tbody key={source}>
      {row(t.apiSources[source], traffic[source])}
      {source === 'client' && clients.map(service => row(t.apiGroups[service.service], service, true))}
    </tbody>)}
  </table>
}
