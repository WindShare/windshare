import type { ReactNode } from 'react'
import { Icon, type IconName } from '../../ui/Icon'
import { Badge } from '../../ui/layout'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { FleetTrends } from '../trends'
import { useFleetTrends } from '../trends/selection'
import type { HistoryResource } from '../trends/use-history'
import { directoryHead, visibleFleet } from '../fleet/cache'
import { summarizeNodes, type FleetSummary } from '../fleet/health'
import { CurrentIssues } from '../fleet/issues'
import { FleetEgress, MissingMetric } from '../fleet/metrics'
import { DirectoryActivity, PublicationStatus } from '../fleet/service'
import { EnrollLink, FleetTitle } from '../fleet/status'
import type { Fleet } from '../fleet/use-fleet'
import { HourlyIncidents } from './hourly-incidents'
import { RelayUsage } from './relay-usage'
import { Today } from './today'
import { ZoneCoverage } from './zone-coverage'
import './overview.css'

function CurrentMetrics({ summary, complete }: { summary: FleetSummary; complete: boolean }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { enabled, fresh, load, intervals, relays, zones } = summary
  const reporting = load?.reportingRelays ?? 0
  const missing = <MissingMetric label={t.noRelayData} />
  const metrics: { icon: IconName; label: string; title?: string; value: ReactNode }[] = [
    { icon: 'server', label: t.healthyHeartbeats, title: t.heartbeatScope,
      value: enabled ? <>{fresh.toLocaleString(locale)} <span className="metric-total">/ {enabled.toLocaleString(locale)}</span></> : '—' },
    { icon: 'network', label: t.activeRelaySessions, value: load ? load.sessions.toLocaleString(locale) : missing },
    { icon: 'globe', label: t.relayEgress, title: t.egressScope, value: <FleetEgress bps={intervals?.bps} /> },
    { icon: 'book', label: t.residentRecords, title: t.residentScope, value: load ? load.residentShares.toLocaleString(locale) : missing },
  ]
  return <section className="current-metrics" aria-label={t.nodeStatus}>
    <dl>{metrics.map(metric => <div key={metric.icon} title={metric.title}>
      <dt><span className="metric-icon"><Icon name={metric.icon} size={17} /></span>{metric.label}</dt>
      <dd>{metric.value}</dd>
    </div>)}</dl>
    <div className="actions metric-coverage">
      {!complete && <a href="#nodes">{t.loadedOnly} <Icon name="right" size={14} /></a>}
      {complete && !relays && <Badge>{t.noRelays}</Badge>}
      {complete && zones.filter(zone => zone.relays > 0 && !zone.primary.confirmed).map(({ zone }) =>
        <Badge key={zone} tone="warning">{t.zones[zone]} · {t.noPrimaryConfirmed}</Badge>)}
      {reporting < relays && <Badge>{t.relayCoverage(reporting, relays)}</Badge>}
      {intervals && intervals.sampledRelays < reporting && <Badge>{t.egressCoverage(intervals.sampledRelays, relays)}</Badge>}
    </div>
    <CurrentIssues summary={summary} />
  </section>
}

export function FleetOverview({ fleet, hourly }: { fleet: Fleet; hourly: HistoryResource }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { snapshot, listed } = visibleFleet(fleet.cache)
  const head = directoryHead(fleet.cache)
  const { directory, activity, node_page } = snapshot
  const trends = useFleetTrends()
  const complete = node_page.next_cursor === null
  const summary = summarizeNodes(node_page.entries, listed)
  const { directory: cert, ticket } = directory.expiring_certificates
  const needsAttention = head.kv_delivery.state !== 'delivered' || directory.validity !== 'current'
    || cert !== null || ticket !== null

  return <div className="view overview">
    <FleetTitle title={t.networkOverview} fleet={fleet} />
    {needsAttention && <div className="actions fleet-meta"><PublicationStatus directory={directory} head={head} /></div>}
    <div className="panel">
      {summary.rows.length ? <CurrentMetrics summary={summary} complete={complete} />
        : <div className="overview-empty">
          <div><h2>{t.noNodes}</h2><p>{t.registerHint}</p></div><EnrollLink />
        </div>}
      <HourlyIncidents history={hourly} inspect={trends.inspectHour} />
      <Today snapshot={snapshot} />
    </div>
    <FleetTrends trends={trends} hourly={hourly} api={fleet.api} activity={activity} nodes={node_page.entries}
      currentRelays={complete ? summary.relays : null} />
    <div className="overview-details">
      {summary.relays > 0 && <ZoneCoverage summary={summary} complete={complete} />}
      <RelayUsage snapshot={snapshot} />
    </div>
    <DirectoryActivity directory={directory} head={head} />
  </div>
}
