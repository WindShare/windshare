import { Badge, DateStamp } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity, DirectoryRevision, Publication } from '../model'
import { ActivityPanel } from './activity-panel'

const PERCENT_DIGITS = 2

function errorRate({ requests, server_errors }: Activity['total'], locale: string) {
  if (!requests) return null
  const rate = server_errors / requests
  const minimum = 1 / (100 * 10 ** PERCENT_DIGITS)
  const tiny = rate > 0 && rate < minimum
  const percent = (tiny ? minimum : rate).toLocaleString(locale, { style: 'percent', maximumFractionDigits: PERCENT_DIGITS })
  return tiny ? '<' + percent : percent
}

export function DirectoryBadges({ head }: { head: DirectoryRevision }) {
  const t = useCopy(networkCopy)
  const label = t.networkDirectory(head.generation, head.serial)
  const delivery = head.kv_delivery
  if (delivery.state === 'delivered') return <Badge>{label}</Badge>
  if (delivery.state === 'unavailable') return <Badge tone="warning">{label} · {t.kvSyncUnavailable}</Badge>
  const failed = delivery.state === 'failed'
  const failures = delivery.mirror_failures
  const exhausted = failures?.fast_retries === 'exhausted'
  return <>
    <Badge tone={failed ? 'warning' : 'neutral'}>{label} · {failed ? t.kvWriteFailed : t.kvWritePending}</Badge>
    {failures && <Badge tone={exhausted ? 'danger' : 'warning'}>
      {t.kvMirrorFailures(failures.consecutive)} · {exhausted ? t.kvRetriesExhausted : t.kvRetryAvailable}
    </Badge>}
  </>
}

export function DirectoryExpiry({ directory }: { directory: Publication }) {
  const t = useCopy(networkCopy)
  if (directory.validity === 'current') return null
  const expired = directory.validity === 'expired'
  return <Badge tone={expired ? 'danger' : 'warning'}>
    {t.directoryVersion(directory.generation, directory.serial)} · {expired ? t.directoryExpired : t.directoryExpires}
    <DateStamp millis={directory.expires * 1000} />
  </Badge>
}

function ActivityBreakdown({ activity }: { activity: Activity }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!activity.total.requests) return <p>{t.noRequests}</p>
  const columns = [
    ['requests', t.requests],
    ['server_errors', t.serverErrors],
    ['rate_limited', t.limited + ' (429)'],
    ['challenges', t.challenges + ' (428)'],
    ['other_4xx', t.other4xx],
  ] as const
  return <table className="breakdown-table activity-table" aria-label={t.serviceActivity}>
    <thead><tr>
      <th scope="col">{t.apiGroup}</th>
      {columns.map(([key, label]) => <th key={key} scope="col">{label}</th>)}
    </tr></thead>
    <tbody>{activity.services.filter(row => row.requests > 0).map(row =>
      <tr key={row.service}>
        <th scope="row">{t.apiGroups[row.service]}</th>
        {columns.map(([key, label]) => <td key={key} data-label={label} data-empty={!row[key]}
          data-errors={key === 'server_errors' && row[key] > 0}>{row[key].toLocaleString(locale)}</td>)}
      </tr>)}</tbody>
  </table>
}

export function ServiceActivity({ activity, directory, head }: {
  activity: Activity; directory: Publication; head: DirectoryRevision
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { total } = activity
  const rate = errorRate(total, locale)
  const delivery = head.kv_delivery
  const summary = <>
    <span>{t.requests} <strong>{total.requests.toLocaleString(locale)}</strong></span>
    <span data-errors={total.server_errors > 0} title={t.serverErrorScope}>{t.serverErrors}{' '}
      <strong>{total.server_errors.toLocaleString(locale)}</strong>{rate && ` (${rate})`}
    </span>
    <span>{t.limited} <strong>{total.rate_limited.toLocaleString(locale)}</strong></span>
    <span>{t.accountsCreated} <strong>{activity.accounts_created.toLocaleString(locale)}</strong></span>
  </>
  return <ActivityPanel activity={activity} kind="service" hasSamples={total.requests > 0} summary={summary}>
    <ActivityBreakdown activity={activity} />
    <small>{t.activityScope} {t.serverErrorScope}</small>
    <div className="activity-directory">
      {directory.validity === 'current' && <span>
        {t.directoryVersion(directory.generation, directory.serial)} · {t.directoryExpires} <DateStamp millis={directory.expires * 1000} />
      </span>}
      {delivery.state === 'delivered' && <span>
        {t.directoryVersion(head.generation, head.serial)} · {t.kvDelivered} <DateStamp millis={delivery.delivered_at_ms} seconds />
      </span>}
    </div>
  </ActivityPanel>
}
