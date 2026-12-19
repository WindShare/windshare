import { Bytes } from '../../ui/layout'
import { useLocale } from '../../ui/use-locale'
import { utcDate } from '../accounting-day'
import { networkCopy } from '../locales'
import type { DailyRelayUsage, Overview } from '../model'
import { Breakdown } from './activity-panel'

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

export function RelayUsage({ days }: { days: Overview['daily_relay_usage'] }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const today = days?.[0]
  const summary = today ? <>
    <span>{t.recordedBytes} <strong><Bytes value={today.bytes} /></strong></span>
    <span>{t.usageAccounts} <strong>{today.accounts.toLocaleString(locale)}</strong></span>
  </> : <span>{days ? t.usagePending : t.usageUnavailable}</span>
  return <Breakdown className="relay-usage" title={t.relayUsage}
    coverage={today && utcDate(today.day) + ' UTC'} summary={summary}>
    {today && days && <UsageHistory days={days} />}
    <small>{t.relayUsageScope}</small>
  </Breakdown>
}
