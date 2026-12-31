import type { ReactNode } from 'react'
import { Icon, type IconName } from '../../ui/Icon'
import { Badge, DateStamp } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { AuthorityClient } from '../api'
import { History } from '../history'
import type { DirectoryRevision, LoadInterval, FleetSnapshot } from '../model'
import type { FleetSummary, NodeIssue } from './health'
import { FleetEgress, MissingMetric, SenderUsage } from './metrics'
import { RelayUsage } from './relay-usage'
import { RelayActivity } from './relay-activity'
import { DirectoryBadges, DirectoryExpiry, ServiceActivity } from './service'
import { ZoneCoverage } from './zone-coverage'

const issueTones = {
  heartbeatOverdue: 'danger',
  connectionPressure: 'warning',
  recentRefusals: 'warning',
  awaitingReport: 'neutral',
  policySyncPending: 'info',
} as const satisfies Record<NodeIssue, string>

export function NodeIssues({ issues, interval }: { issues: NodeIssue[]; interval?: LoadInterval }) {
  const t = useCopy(networkCopy)
  if (!issues.length) return null
  const refusals = interval && (interval.admission_refusals > 0
    ? t.intervalRefusals(interval.admission_refusals, interval.seconds)
    : t.connectionRefusalsIn(interval.seconds))
  return <span className="node-issues">{issues.map(issue =>
    <Badge key={issue} tone={issueTones[issue]}>{issue === 'recentRefusals' && refusals ? refusals : t[issue]}</Badge>)}</span>
}

export function NodeFilters({ summary, selected, select }: {
  summary: FleetSummary; selected: NodeIssue | null; select: (issue: NodeIssue | null) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const issues = (Object.keys(issueTones) as NodeIssue[]).filter(issue => issue === selected || summary.counts[issue] > 0)
  if (!issues.length) return null
  return <div className="node-filters" role="group" aria-label={t.filterNodes}>
    <button type="button" aria-pressed={selected === null} onClick={() => select(null)}>
      {t.allNodes} <span>{summary.rows.length.toLocaleString(locale)}</span>
    </button>
    {issues.map(issue => <button key={issue} type="button" data-tone={issueTones[issue]}
      aria-pressed={selected === issue} onClick={() => select(selected === issue ? null : issue)}>
      {t[issue]} <span>{summary.counts[issue].toLocaleString(locale)}</span>
    </button>)}
  </div>
}

export function FleetOverview({ summary, snapshot, head, api }: {
  summary: FleetSummary; snapshot: FleetSnapshot; head: DirectoryRevision; api: AuthorityClient
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { directory, activity, account_count, node_page } = snapshot
  const { enabled, fresh, load, senderSlots, intervals, versionCount, relays } = summary
  const reportingRelays = load?.reportingRelays ?? 0
  const complete = node_page.next_cursor === null
  const expiry = directory.expiring_certificates
  const missing = <MissingMetric label={t.noRelayData} />
  const metrics: { icon: IconName; label: string; title?: string; value: ReactNode }[] = [
    { icon: 'server', label: t.healthyHeartbeats, title: t.heartbeatScope,
      value: enabled ? <>{fresh.toLocaleString(locale)} <span className="metric-total">/ {enabled.toLocaleString(locale)}</span></> : '—' },
    { icon: 'access', label: t.senderSlots, title: t.senderScope, value: <SenderUsage slots={senderSlots} /> },
    { icon: 'network', label: t.activeRelaySessions, value: load ? load.sessions.toLocaleString(locale) : missing },
    { icon: 'globe', label: t.relayEgress, title: t.egressScope, value: <FleetEgress bps={intervals?.bps} /> },
    { icon: 'book', label: t.residentRecords, title: t.residentScope, value: load ? load.residentShares.toLocaleString(locale) : missing },
    { icon: 'user', label: t.registeredAccounts, value: account_count.toLocaleString(locale) },
  ]

  return <>
    <div className="actions fleet-meta">
      {node_page.entries.length > 0 ? <small>
        {complete ? t.enrolledCount : t.loadedNodes} {node_page.entries.length.toLocaleString(locale)}
        {' · '}{complete ? t.listedCount : t.loadedListed} {summary.listedCount.toLocaleString(locale)}
      </small> : <small>{t.registeredAccounts} {account_count.toLocaleString(locale)}</small>}
      <DirectoryBadges head={head} />
      {!complete && <Badge tone="info">{t.loadedOnly}</Badge>}
      {complete && node_page.entries.length > 0 && !relays && <Badge>{t.noRelays}</Badge>}
      {reportingRelays < relays && <Badge>{t.relayCoverage(reportingRelays, relays)}</Badge>}
      {senderSlots && senderSlots.reportingRelays < reportingRelays && <Badge>{t.senderCoverage(senderSlots.reportingRelays, relays)}</Badge>}
      {intervals && intervals.sampledRelays < reportingRelays && <Badge>{t.egressCoverage(intervals.sampledRelays, relays)}</Badge>}
      {versionCount > 1 && <Badge tone="info">{complete ? t.multipleVersions(versionCount) : t.multipleLoadedVersions(versionCount)}</Badge>}
      <DirectoryExpiry directory={directory} />
      {expiry.directory !== null && <Badge tone="warning">{t.directoryCertExpiry} · <DateStamp millis={expiry.directory * 1000} /></Badge>}
      {expiry.ticket !== null && <Badge tone="warning">{t.ticketCertExpiry} · <DateStamp millis={expiry.ticket * 1000} /></Badge>}
    </div>
    <div className="panel">
      {node_page.entries.length > 0 && <dl className="node-overview fleet-overview" aria-label={t.networkOverview}>
        {metrics.map(metric => <div key={metric.icon} title={metric.title}>
          <dt><span className="metric-icon"><Icon name={metric.icon} /></span>{metric.label}</dt>
          <dd>{metric.value}</dd>
        </div>)}
      </dl>}
      {relays > 0 && <ZoneCoverage zones={summary.zones} complete={complete} />}
      <RelayActivity activity={activity} currentRelays={complete ? relays : null} />
      <ServiceActivity activity={activity} directory={directory} head={head} />
      <RelayUsage days={snapshot.daily_relay_usage} />
      <History api={api} />
    </div>
  </>
}
