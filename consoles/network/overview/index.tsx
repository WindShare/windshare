import { useMemo, type ReactNode } from 'react'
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
import { NodeCapacity } from './capacity'
import { currentHealth } from './health'
import { HealthSummary } from './health-summary'
import { HourlyIncidents } from './hourly-incidents'
import { RelayUsage } from './relay-usage'
import { AccountQuota } from './quota'
import { Today } from './today'
import { ZoneCoverage } from './zone-coverage'
import './overview.css'

function CurrentMetrics({ summary, complete, missingCounters }: {
  summary: FleetSummary; complete: boolean; missingCounters: boolean
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { enabled, fresh, load, intervals, relays } = summary
  const reporting = load?.reportingRelays ?? 0
  const sampled = intervals?.sampledRelays ?? 0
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
      {reporting < relays && <Badge>{t.relayCoverage(reporting, relays)}</Badge>}
      {sampled < reporting && <Badge>{t.egressCoverage(sampled, relays)}</Badge>}
      {missingCounters && <Badge>{t.partialRefusals}</Badge>}
    </div>
    <CurrentIssues summary={summary} />
  </section>
}

export function FleetOverview({ fleet, hourly }: { fleet: Fleet; hourly: HistoryResource }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { snapshot, summary } = useMemo(() => {
    const { snapshot, listed } = visibleFleet(fleet.cache)
    return { snapshot, summary: summarizeNodes(snapshot.node_page.entries, listed) }
  }, [fleet.cache])
  const head = directoryHead(fleet.cache)
  const { directory, activity, node_page } = snapshot
  const complete = node_page.next_cursor === null
  const trends = useFleetTrends(activity, complete ? summary.relays : null)
  const health = currentHealth({ summary, complete, activity, directory, head, stale: !!fleet.error || fleet.cache.invalidated })

  return <div className="view overview">
    <FleetTitle title={t.networkOverview} fleet={fleet} />
    <div className="panel overview-snapshot">
      <HealthSummary health={health} activity={activity} inspectApi={trends.inspectApi} inspectError={trends.inspectError} />
      {health.publicationIssue && <div className="actions fleet-meta"><PublicationStatus directory={directory} head={head} /></div>}
      {summary.rows.length ? <CurrentMetrics summary={summary} complete={complete} missingCounters={health.missingCounters} />
        : <div className="overview-empty">
          <div><h2>{t.noNodes}</h2><p>{t.registerHint}</p></div><EnrollLink />
        </div>}
    </div>
    <div className="panel overview-history" data-capacity={!!hourly.data?.capacity}>
      <HourlyIncidents history={hourly} inspect={trends.inspectHour} />
      <Today snapshot={snapshot} />
      {hourly.data && <NodeCapacity data={hourly.data} nodes={node_page.entries} api={fleet.api} />}
    </div>
    <FleetTrends trends={trends} hourly={hourly} api={fleet.api} nodes={node_page.entries} />
    <div className="overview-details">
      {summary.relays > 0 && <ZoneCoverage summary={summary} complete={complete} />}
      <RelayUsage snapshot={snapshot} />
    </div>
    <AccountQuota api={fleet.api} />
    <DirectoryActivity directory={directory} head={head} />
  </div>
}
