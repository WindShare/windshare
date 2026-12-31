import { useMemo, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { Bytes } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { dailyUsageAt, utcDate } from '../accounting-day'
import { SECONDS_PER_DAY } from '../duration'
import { FleetEgress, MissingMetric } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { Overview } from '../model'
import { SampleDetails } from '../trends/SampleDetails'
import { trendFormat, type TrendFormat } from '../trends/format'
import { historyPoint, type Point } from '../trends/series'
import type { DailyMetric, FleetTrendNavigation } from './navigation'

function Coverage({ point, format }: { point: Point | null; format: TrendFormat }) {
  const t = useCopy(networkCopy)
  if (!point) return <small role="status">{t.todayUnavailable}</small>
  const detail = format.detail(point, 'bandwidth')
  if (detail) return <SampleDetails label={t.partialData}>{detail}</SampleDetails>
  if (point.coverage?.kind === 'period' && !point.coverage.observed_minutes) return <small>{t.collectingMinutes}</small>
  if (point.values.sessions === undefined) return <small>{t.noRelaySamples}</small>
  return null
}

type InspectDay = FleetTrendNavigation['inspectDay']

export function Today({ snapshot, inspect }: { snapshot: Overview; inspect: InspectDay }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { today, activity, daily_relay_usage: days } = snapshot
  const { day, usage } = dailyUsageAt(days, activity.sampled_at)
  const format = useMemo(() => trendFormat(locale, 'days'), [locale])
  const point = today && historyPoint(today, 'fleet')
  const values = point?.values
  const missing = <MissingMetric label={today ? t.noSample : t.todayUnavailable} />
  function reading(key: DailyMetric, label: string, value: ReactNode, fallback = missing, scope?: string) {
    return <div title={scope}>
      <dt>{value === undefined ? label : <button type="button" onClick={() => inspect(day * SECONDS_PER_DAY, key)}>
        {label}<Icon name="right" size={13} /><span className="sr-only">{t.days}</span>
      </button>}</dt>
      <dd>{value ?? fallback}</dd>
    </div>
  }
  return <section className="today" aria-label={t.today}>
    <div className="today-heading">
      <h2>{t.today}</h2>
      <small><time dateTime={utcDate(day)}>{utcDate(day)}</time> UTC</small>
      <Coverage point={point} format={format} />
    </div>
    <dl>
      {reading('volume', t.egressBytes, values?.volume === undefined ? undefined : <Bytes value={String(values.volume)} />, missing, t.peakScope)}
      {reading('egress', t.peakEgress, values?.egress === undefined ? undefined : <FleetEgress bps={values.egress} />, missing, t.peakScope)}
      {reading('created', t.accountsCreated, values?.created?.toLocaleString(locale),
        <MissingMetric label={today ? t.noApiSample : t.todayUnavailable} />)}
      {reading('active', t.activeAccounts, usage?.accounts.toLocaleString(locale),
        <MissingMetric label={days?.length === 0 ? t.usagePending : t.usageUnavailable} />, t.relayUsageScope)}
    </dl>
  </section>
}
