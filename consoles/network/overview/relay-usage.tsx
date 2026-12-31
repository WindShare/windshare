import { Bytes } from '../../ui/layout'
import { useLocale } from '../../ui/use-locale'
import { dailyUsageAt, utcDate } from '../accounting-day'
import { networkCopy } from '../locales'
import type { Overview } from '../model'
import type { DailyRelayUsage } from '../trends/model'
import { Breakdown } from '../fleet/breakdown'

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
  const { daily_relay_usage: days, account_count, activity } = snapshot
  const { day, usage } = dailyUsageAt(days, activity.sampled_at)
  const recorded = usage
    ? <span><time dateTime={utcDate(day)}>{utcDate(day)}</time> UTC · {t.recordedBytes} <strong><Bytes value={usage.bytes} /></strong></span>
    : <span>{days?.length === 0 ? t.usagePending : t.usageUnavailable}</span>
  return <Breakdown className="relay-usage" title={t.relayUsage} coverage={<small>{t.usageHistory}</small>} summary={recorded}>
    <div className="daily-accounts"><a href="#accounts">{t.registeredAccounts}</a>
      <strong>{account_count.toLocaleString(locale)}</strong></div>
    {days && days.length > 0 && <>
      <UsageHistory days={days} />
      <small>{t.relayUsageScope}</small>
    </>}
  </Breakdown>
}
