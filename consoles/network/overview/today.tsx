import { useMemo } from 'react'
import { Icon } from '../../ui/Icon'
import { Bytes } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { dailyUsageAt, utcDate } from '../accounting-day'
import { FleetEgress, MissingMetric } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { Overview } from '../model'
import { trendFormat } from '../trends/format'
import { historyHighlights, type Highlight } from '../trends/highlights'
import type { Period } from '../trends/model'
import { historyPoint } from '../trends/series'
import { HighlightTotal } from '../trends/summary'

function Coverage({ period }: { period: Period | null }) {
  const t = useCopy(networkCopy)
  if (!period) return <small role="status">{t.todayUnavailable}</small>
  const { coverage } = period
  if (coverage?.expected_minutes === 0) return <small>{t.collectingMinutes}</small>
  if (coverage && coverage.sampled_minutes < coverage.expected_minutes) return <small data-gap="true">
    {t.historyCoverage(coverage.heartbeat_minutes, coverage.sampled_minutes, coverage.expected_minutes, coverage.scope)}
  </small>
  if (!period.relay) return <small>{t.noRelaySamples}</small>
  return null
}

export function Today({ snapshot, inspect }: { snapshot: Overview; inspect: (highlight: Highlight) => void }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { today, activity, daily_relay_usage: days } = snapshot
  const { day, usage } = dailyUsageAt(days, activity.sampled_at)
  const format = useMemo(() => trendFormat(locale, 'days'), [locale])
  const point = today && historyPoint(today, 'fleet')
  const values = point?.values
  const highlights = point ? historyHighlights({ range: 'days', scope: 'fleet', points: [point] }) : []
  const missing = <MissingMetric label={today ? t.noSample : t.todayUnavailable} />
  return <section className="today" aria-label={t.today}>
    <div className="today-heading">
      <h2>{t.today}</h2>
      <small><time dateTime={utcDate(day)}>{utcDate(day)}</time> UTC</small>
      <Coverage period={today} />
    </div>
    <dl>
      <div title={t.peakScope}><dt>{t.egressBytes}</dt>
        <dd>{values?.volume === undefined ? missing : <Bytes value={String(values.volume)} />}</dd></div>
      <div title={t.peakScope}><dt>{t.peakEgress}</dt>
        <dd>{values?.egress === undefined ? missing : <FleetEgress bps={values.egress} />}</dd></div>
      <div><dt>{t.accountsCreated}</dt>
        <dd>{values?.created?.toLocaleString(locale) ?? <MissingMetric label={today ? t.noApiSample : t.todayUnavailable} />}</dd></div>
      <div title={t.relayUsageScope}><dt>{t.activeAccounts}</dt>
        <dd>{usage?.accounts.toLocaleString(locale) ?? <MissingMetric label={days?.length === 0 ? t.usagePending : t.usageUnavailable} />}</dd></div>
    </dl>
    {values && highlights.length > 0 && <div className="trend-highlights today-highlights">
      {highlights.map(highlight => <button key={highlight.metric} type="button" data-metric={highlight.metric}
        onClick={() => inspect(highlight)}>
        <HighlightTotal highlight={highlight} values={values} fleet format={format} />
        <Icon name="right" size={14} />
      </button>)}
    </div>}
  </section>
}
