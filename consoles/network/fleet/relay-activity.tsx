import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity } from '../model'
import { ActivityPanel } from './activity-panel'
import { FleetEgress, MissingMetric } from './metrics'

export function RelayActivity({ activity, currentRelays }: { activity: Activity; currentRelays: number | null }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const reports = activity.minutes.flatMap(minute => minute?.relay ?? [])
  // Recent history remains useful after the last relay has been disabled.
  if (!reports.length && currentRelays === 0) return null
  const intervals = reports.flatMap(report => report.intervals ?? [])
  const peak = (key: 'active_sessions' | 'resident_shares') =>
    Math.max(...reports.map(report => report[key])).toLocaleString(locale)
  const peakEgress = intervals.length ? Math.max(...intervals.map(i => i.egress_bps)) : undefined
  const refusals = intervals.reduce((sum, interval) => sum + interval.admission_refusals, 0)
  const summary = reports.length ? <>
    <span>{t.peakEgress} <strong><FleetEgress bps={peakEgress} /></strong></span>
    <span>{t.peakSessions} <strong>{peak('active_sessions')}</strong></span>
    <span title={t.residentScope}>{t.peakShares} <strong>{peak('resident_shares')}</strong></span>
    <span data-refusals={refusals > 0}>{t.admissionRefusals} <strong>
      {intervals.length ? refusals.toLocaleString(locale) : <MissingMetric label={t.noInterval} />}
    </strong></span>
  </> : <span>{t.noRelaySamples}</span>
  return <ActivityPanel activity={activity} kind="relay" currentRelays={currentRelays} hasSamples={reports.length > 0} summary={summary}>
    <small>{t.relayTrendScope} {t.residentScope}</small>
  </ActivityPanel>
}
