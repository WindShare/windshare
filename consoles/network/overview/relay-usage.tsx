import { Bytes } from '../../ui/layout'
import { useLocale } from '../../ui/use-locale'
import { dailyUsageAt, utcDate } from '../accounting-day'
import { networkCopy } from '../locales'
import type { DailyRelayUsage, Overview } from '../model'
import { Breakdown } from '../fleet/breakdown'
import { MissingMetric } from '../fleet/metrics'

function UsageHistory({ days }: { days: DailyRelayUsage[] }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const peak = Math.max(...days.map(day => Number(day.bytes)))
  return <table className="breakdown-table usage-table" aria-label={t.relayUsage}>
    <thead><tr>
      <th scope="col">{t.usageDate}</th>
      <th scope="col">{t.recordedBytes}</th>
      <th scope="col">{t.usageAccounts}</th>
    </tr></thead>
    <tbody>{days.map(({ day, bytes, accounts }) => {
      const date = utcDate(day)
      return <tr key={day}>
        <th scope="row"><time dateTime={date}>{date}</time></th>
        <td><div>
          {peak > 0 && <svg aria-hidden="true">
            <rect width={Number(bytes) / peak * 100 + '%'} height="100%" rx="3" />
          </svg>}
          <Bytes value={bytes} />
        </div></td>
        <td>{accounts.toLocaleString(locale)}</td>
      </tr>
    })}</tbody>
  </table>
}

export function RelayUsage({ snapshot }: { snapshot: Overview }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { daily_relay_usage: days, account_count, accounts_created_today: created, activity } = snapshot
  const { day, usage } = dailyUsageAt(days, activity.sampled_at)
  const missing = <MissingMetric label={t.usageUnavailable} />
  return <section className="panel daily-summary">
    <div className="section-title">
      <h2>{t.today}</h2><small><time dateTime={utcDate(day)}>{utcDate(day)}</time> UTC</small>
    </div>
    <dl>
      <dt>{t.accountsCreated}</dt><dd>{created?.toLocaleString(locale) ?? <MissingMetric label={t.noApiSample} />}</dd>
      <dt>{t.activeAccounts}</dt><dd>{usage?.accounts.toLocaleString(locale) ?? missing}</dd>
      <dt>{t.recordedBytes}</dt><dd>{usage ? <Bytes value={usage.bytes} /> : missing}</dd>
    </dl>
    {!usage && <small>{days?.length === 0 ? t.usagePending : t.usageUnavailable}</small>}
    <div className="daily-accounts"><a href="#accounts">{t.registeredAccounts}</a>
      <strong>{account_count.toLocaleString(locale)}</strong></div>
    {days && days.length > 0 && <Breakdown className="relay-usage" title={t.usageHistory} summary={null}>
      <UsageHistory days={days} />
      <small>{t.relayUsageScope}</small>
    </Breakdown>}
  </section>
}
