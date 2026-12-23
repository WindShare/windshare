import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { AdmissionCounts, FleetSummary } from './health'
import { FleetEgress, MissingMetric, SenderUsage } from './metrics'

function AdmissionRatio({ counts }: { counts: AdmissionCounts }) {
  const { locale } = useLocale()
  const { total, confirmed, missing } = counts
  if (!total) return <>{confirmed.toLocaleString(locale)}</>
  return <>{!confirmed && missing > 0
    ? <MissingMetric label={networkCopy[locale].noRelayData} />
    : confirmed.toLocaleString(locale)} / {total.toLocaleString(locale)}</>
}

function SampleCoverage({ count, total }: { count?: number; total: number }) {
  const t = useCopy(networkCopy)
  return count && count < total ? <small>{t.sampleCoverage(count, total)}</small> : null
}

export function ZoneCoverage({ zones, complete }: { zones: FleetSummary['zones']; complete: boolean }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const rows = zones.filter(zone => zone.relays > 0)
  const columns = [t.zone, t.activeAdmissions, t.canaryAdmissions, t.senderSlots, t.zoneSessions, t.zoneEgress, t.zoneRefusals]
  return <details className="fleet-breakdown zone-coverage">
    <summary>
      <span className="breakdown-title"><strong>{t.primaryAdmissions}</strong></span>
      {(complete ? zones : rows).map(({ zone, primary, relays }) => {
        const gap = complete && relays > 0 && primary.confirmed === 0
        const empty = relays ? t.canaryOnly : t.noRelays
        return <span key={zone} className="zone-status" data-gap={gap}>
          {gap && <><Icon name="alert" size={15} /><span className="sr-only">{t.noPrimaryConfirmed} · </span></>}
          {t.zones[zone]} <strong>{complete && !primary.total ? empty : <AdmissionRatio counts={primary} />}</strong>
        </span>
      })}
      <Icon name="down" size={16} />
    </summary>
    <div className="breakdown-body">
      <table className="breakdown-table zone-table" aria-label={t.primaryAdmissions}>
        <thead><tr>{columns.map(label => <th key={label} scope="col">{label}</th>)}</tr></thead>
        <tbody>{rows.map(({ zone, primary, canary, relays, load, senderSlots, intervals }) =>
          <tr key={zone}>
            <th scope="row">{t.zones[zone]}</th>
            <td><AdmissionRatio counts={primary} /></td>
            <td><AdmissionRatio counts={canary} /></td>
            <td>
              <SenderUsage slots={senderSlots} />
              <SampleCoverage count={senderSlots?.reportingRelays} total={relays} />
            </td>
            <td>
              {load ? load.sessions.toLocaleString(locale) : <MissingMetric label={t.noRelayData} />}
              <SampleCoverage count={load?.reportingRelays} total={relays} />
            </td>
            <td>
              <FleetEgress bps={intervals?.bps} />
              <SampleCoverage count={intervals?.sampledRelays} total={relays} />
            </td>
            <td>
              {intervals ? intervals.refusals.toLocaleString(locale) : <MissingMetric label={t.noInterval} />}
              <SampleCoverage count={intervals?.sampledRelays} total={relays} />
            </td>
          </tr>)}</tbody>
      </table>
      <small>{t.admissionScope}</small>
    </div>
  </details>
}
