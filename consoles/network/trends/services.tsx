import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { RefusalBreakdown } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { AffectedService, ApiIssue, ApiSummary } from './api-summary'
import { apiTraffic, clientServices, apiSources, type ApiSource, type ApiTraffic, type TrafficCounts } from './api-traffic'
import { errorCount, type TrendFormat } from './format'
import type { Activity, ActivityMinute, ApiPeriod, HistoryRange, Service } from './model'
import type { Point } from './series'

export function ApiRequests({ traffic }: { traffic: ApiTraffic }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  return <span className="api-sources">{apiSources.map(source => {
    const counts = traffic[source]
    const { requests, server_errors, rate_limited } = counts
    return <span className="api-requests" key={source}>
      <span>{t.apiSources[source]} <strong>{requests ? requests.toLocaleString(locale) : t.apiIdle}</strong></span>
      {server_errors > 0 && <strong className="api-errors" title={t.serverErrorScope}>
        {t.serverErrors} {errorCount(counts, locale)}
      </strong>}
      {rate_limited > 0 && <span>{t.limited} {rate_limited.toLocaleString(locale)}</span>}
    </span>
  })}</span>
}

export function RequestSummary({ api, range, format, inspect }: {
  api: ApiSummary; range: HistoryRange | 'live'; format: TrendFormat; inspect: (start: number, issue: ApiIssue) => void
}) {
  const t = useCopy(networkCopy)
  const live = range === 'live'
  if (live && !Object.values(api.limits).some(Boolean)) return null
  return <div className="trend-totals">
    {!live && <><span>{t[range]}</span><ApiRequests traffic={api.totals} /></>}
    {apiSources.map(source => {
      const sample = api.limits[source]
      return sample && <button key={source} type="button" className="quiet limit-peak"
        onClick={() => inspect(sample.peak.start, { source, counter: 'rate_limited' })}>
        {t.apiSources[source]} · 429 {t.peakPeriod} · {format.peak(sample.peak)}{!live && ' UTC'} <Icon name="right" size={14} />
      </button>
    })}
  </div>
}

export function ListenerCounts({ point, time }: { point: Point; time: string }) {
  const t = useCopy(networkCopy)
  const { listener } = point
  if (!listener && point.values.refusals === undefined) return null
  return <div className="trend-refusals">
    <strong>{t.connectionRefusals} · {time}</strong>
    {listener ? <RefusalBreakdown counts={listener.all} /> : <small>{t.noRefusalData}</small>}
    {listener?.partial && <small>{t.incidentGaps.listener}</small>}
  </div>
}

export function ServiceIncident({ focus, time }: { focus: AffectedService; time: string }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { issue, origin, counts } = focus
  const label = origin ? t.apiGroups[origin] : t.apiSources[issue.source]
  return <div className="service-incident" role="status">
    {'operation' in issue && <strong>{t.selectedError} · {t.apiOperations[issue.operation]}</strong>}
    <span>{label} · {issue.counter === 'server_errors'
      ? t.serverErrors + ' ' + errorCount(counts, locale, 'fraction')
      : t.limited + ' (429) ' + counts.rate_limited.toLocaleString(locale)}</span>
    <span>{time}</span>
  </div>
}

export function ServiceTable({ report, time, selected }: {
  report: Activity | ActivityMinute | ApiPeriod | null; time: string; selected?: AffectedService
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!report) return <small>{t.noApiSample}</small>
  const live = 'total' in report || 'challenges' in report
  const title = t.serviceActivity + ' · ' + (live && !('total' in report) ? t.pinnedMinute + ' · ' : '') + time
  const total = 'total' in report ? report.total : report
  if (live && !total.requests) return <>{title}<small role="status">{t.noRequests}</small></>
  const traffic = apiTraffic([report])
  const clients = clientServices(report)
  const labels = {
    requests: t.requests, server_errors: t.serverErrors, rate_limited: t.limited + ' (429)',
    challenges: t.challenges + ' (428)', other_4xx: t.other4xx,
  }
  function cell(key: keyof typeof labels, count: number, text = count.toLocaleString(locale)) {
    return <td data-label={labels[key]} data-empty={key !== 'requests' && !count} data-errors={key === 'server_errors' && count > 0}>
      {text}
    </td>
  }
  function row(counts: TrafficCounts & ({ service: Service } | { source: ApiSource })) {
    const detail = 'service' in counts
    const label = detail ? t.apiGroups[counts.service] : t.apiSources[counts.source]
    const focused = detail ? counts.service === selected?.origin : !selected?.origin && counts.source === selected?.issue.source
    return <tr key={label} data-detail={detail} data-selected={focused}>
      <th scope="row">{label}</th>
      {cell('requests', counts.requests)}
      {cell('server_errors', counts.server_errors, errorCount(counts, locale))}
      {cell('rate_limited', counts.rate_limited)}
      {live && 'challenges' in counts && <>{cell('challenges', counts.challenges)}{cell('other_4xx', counts.other_4xx)}</>}
    </tr>
  }

  return <table className="breakdown-table activity-table">
    <caption>{title}</caption>
    <thead><tr>
      <th scope="col">{t.apiGroup}</th>
      <th scope="col">{labels.requests}</th>
      <th scope="col">{labels.server_errors}</th>
      <th scope="col">{labels.rate_limited}</th>
      {live && <><th scope="col">{labels.challenges}</th><th scope="col">{labels.other_4xx}</th></>}
    </tr></thead>
    {apiSources.map(source => <tbody key={source}>
      {row({ ...traffic[source], source })}
      {source === 'client' && clients.map(row)}
    </tbody>)}
  </table>
}
