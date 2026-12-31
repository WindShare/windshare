import { useMemo } from 'react'
import { Bytes } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { dailyUsageAt, utcDate } from '../accounting-day'
import { FleetEgress, MissingMetric } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { Overview } from '../model'
import { SampleDetails } from '../trends/SampleDetails'
import { trendFormat, type TrendFormat } from '../trends/format'
import { historyPoint, type Point } from '../trends/series'

function Coverage({ point, format }: { point: Point | null; format: TrendFormat }) {
  const t = useCopy(networkCopy)
  if (!point) return <small role="status">{t.todayUnavailable}</small>
  const detail = format.detail(point, 'bandwidth')
  if (detail) return <SampleDetails label={t.partialData}>{detail}</SampleDetails>
  if (point.coverage?.kind === 'period' && !point.coverage.observed_minutes) return <small>{t.collectingMinutes}</small>
  if (point.values.sessions === undefined) return <small>{t.noRelaySamples}</small>
  return null
}

export function Today({ snapshot }: { snapshot: Overview }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { today, activity, daily_relay_usage: days } = snapshot
  const { day, usage } = dailyUsageAt(days, activity.sampled_at)
  const format = useMemo(() => trendFormat(locale, 'days'), [locale])
  const point = today && historyPoint(today, 'fleet')
  const values = point?.values
  const missing = <MissingMetric label={today ? t.noSample : t.todayUnavailable} />
  return <section className="today" aria-label={t.today}>
    <div className="today-heading">
      <h2>{t.today}</h2>
      <small><time dateTime={utcDate(day)}>{utcDate(day)}</time> UTC</small>
      <Coverage point={point} format={format} />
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
  </section>
}
