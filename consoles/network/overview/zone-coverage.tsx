import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { Breakdown } from '../fleet/breakdown'
import type { AdmissionCounts, FleetSummary } from '../fleet/health'
import { FleetEgress, MissingMetric, SenderUsage } from '../fleet/metrics'

export function AdmissionRatio({ counts }: { counts: AdmissionCounts }) {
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

export function ZoneCoverage({ summary, complete }: { summary: FleetSummary; complete: boolean }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { zones, senderSlots, relays } = summary
  const rows = zones.filter(zone => zone.relays > 0)
  const columns = [t.zone, t.activeAdmissions, t.canaryAdmissions, t.senderSlots, t.zoneSessions, t.zoneEgress, t.admissionRefusals]
  const limited = senderSlots && senderSlots.reportingRelays < relays
  return <Breakdown className="zone-coverage" title={t.zoneStatus}
    coverage={!complete && <small>{t.loadedOnly}</small>}
    summary={<span title={t.senderScope}>{t.senderSlots} <SenderUsage slots={senderSlots} />
      {limited && <small> · {t.senderCoverage(senderSlots.reportingRelays, relays)}</small>}
    </span>}>
    <table className="breakdown-table zone-table" aria-label={t.primaryAdmissions}>
      <thead><tr>{columns.map(label => <th key={label} scope="col">{label}</th>)}</tr></thead>
      <tbody>{(complete ? zones : rows).map(({ zone, primary, canary, relays, load, senderSlots, intervals }) =>
        <tr key={zone}>
          <th scope="row">{t.zones[zone]}</th>
          <td>{complete && !relays ? t.noRelays
            : <span className="zone-status" data-gap={complete && !primary.confirmed}>
              {complete && !primary.confirmed && <><Icon name="alert" size={15} /><span className="sr-only">{t.noPrimaryConfirmed}</span></>}
              {complete && !primary.total ? t.canaryOnly : <AdmissionRatio counts={primary} />}
            </span>}</td>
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
  </Breakdown>
}
