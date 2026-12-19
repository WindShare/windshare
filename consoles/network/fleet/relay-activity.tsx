import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity } from '../model'
import { ActivityPanel } from './activity-panel'
import { FleetEgress, MissingMetric } from './metrics'

export function RelayActivity({ activity, relays }: { activity: Activity; relays: number }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const reports = activity.minutes.flatMap(minute => minute?.relay ?? [])
  // Recent history remains useful after the last relay has been disabled.
  if (!reports.length && !relays) return null
  const intervals = reports.flatMap(report => report.intervals ?? [])
  const peakSessions = Math.max(...reports.map(report => report.active_sessions))
  const peakEgress = intervals.length ? Math.max(...intervals.map(i => i.egress_bps)) : undefined
  const refusals = intervals.reduce((sum, interval) => sum + interval.admission_refusals, 0)
  const summary = reports.length ? <>
    <span>{t.peakEgress} <strong><FleetEgress bps={peakEgress} /></strong></span>
    <span>{t.peakSessions} <strong>{peakSessions.toLocaleString(locale)}</strong></span>
    <span data-refusals={refusals > 0}>{t.admissionRefusals} <strong>
      {intervals.length ? refusals.toLocaleString(locale) : <MissingMetric label={t.noInterval} />}
    </strong></span>
  </> : <span>{t.noRelaySamples}</span>
  return <ActivityPanel activity={activity} kind="relay" hasSamples={reports.length > 0} summary={summary}>
    <small>{t.relayTrendScope}</small>
  </ActivityPanel>
}
