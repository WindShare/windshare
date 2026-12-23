import { useState, type ReactNode } from 'react'
import {
  nodeHealth, policyConfirmed, reportedPolicyVersion, servesRelay, summarizeNodes, type FleetSummary, type NodeIssue,
} from './fleet/health'
import { FleetOverview, NodeFilters, NodeIssues } from './fleet/overview'
import { directoryHead, visibleFleet } from './fleet/cache'
import type { Fleet } from './fleet/use-fleet'
import type { NodeView } from './fleet/use-node'
import { FleetControls } from './fleet/operations'
import { DirectoryBadges } from './fleet/service'
import { MissingMetric, NodeEgress, RefusalBreakdown, SenderUsage } from './fleet/metrics'
import { useAction } from '../ui/activity'
import { message } from '../ui/locale'
import { useCopy } from '../ui/use-locale'
import { sharedCopy } from '../ui/locales'
import { networkCopy } from './locales'
import { BackLink, Badge, Bytes, DateStamp, EmptyState, Notice, ReadError } from '../ui/layout'
import { Icon } from '../ui/Icon'
import type {
  DirectoryRevision, LoadReport, NodeBuild, NodeDetails, NodeSnapshot, NodeSpec, NodeState,
  PoolLoad, PolicyChange, PublicConnectionLoad,
} from './model'

type BadgeTone = 'neutral' | 'good' | 'warning' | 'info'

const SHORT_COMMIT_LENGTH = 8
const STATE_TONES = { canary: 'info', active: 'good', draining: 'warning', disabled: 'neutral' } as const

function poolLimits(pool: PoolLoad, anonymous: boolean, t: typeof networkCopy.en) {
  const limits = [t.standardLimit(pool.standard_limit)]
  if (anonymous && pool.anonymous_limit < pool.standard_limit) limits.push(t.anonymousLimit(pool.anonymous_limit))
  return limits
}

function ConnectionPool({ label, pool, anonymous, pressured, extra }: {
  label: string; pool: PoolLoad; anonymous: boolean; pressured: boolean; extra?: string
}) {
  const t = useCopy(networkCopy)
  const usage = `${pool.in_use} / ${pool.limit}`
  const thresholds = poolLimits(pool, anonymous, t).join(' · ')
  // Expand global thresholds only under live pool pressure: cumulative or
  // per-source refusals can appear at low occupancy, while hover still exposes them.
  return <><dt>{label}</dt><dd title={thresholds}>
    {pressured ? <Badge tone="warning">{usage}</Badge> : usage}
    {pool.refusals > 0 ? ` · ${t.totalRefusals(pool.refusals)}` : ''}
    {extra ? ` · ${extra}` : ''}
    {pressured && <small>{thresholds}</small>}
  </dd></>
}

function PublicConnectionCeiling({ pool, pressured }: { pool: PublicConnectionLoad; pressured: boolean }) {
  const t = useCopy(networkCopy)
  const total = pool.senders + pool.receivers
  const usage = `${total} / ${pool.limit}`
  return <><dt>{t.publicConnectionCeiling}</dt><dd>
    {pressured ? <Badge tone="warning">{usage}</Badge> : usage}
    {pool.refusals > 0 ? ` · ${t.totalRefusals(pool.refusals)}` : ''}
    <small>{t.publicPoolBreakdown(pool.senders, pool.sender_limit, pool.receivers)}</small>
  </dd></>
}

function NodeVersionCell({ build }: { build?: NodeBuild }) {
  const t = useCopy(networkCopy)
  if (!build) return <span title={t.unreportedVersion}>—</span>
  const shortCommit = build.commit.slice(0, SHORT_COMMIT_LENGTH)
  if (build.release) {
    return <><code title={build.commit}>{build.release}</code><small><code title={build.commit}>{shortCommit}</code></small></>
  }
  return <span className="version-inline">
    <code title={build.commit}>{shortCommit}</code>
    {build.dirty && <Badge tone="warning">{t.dirtyBuild}</Badge>}
  </span>
}

function NodeVersionDetail({ build }: { build: NodeBuild | undefined }) {
  const t = useCopy(networkCopy)
  if (!build) return <>{t.unreportedVersion}</>
  if (build.release) {
    return <><code>{build.release}</code><small><code>{build.commit}</code></small></>
  }
  return <span className="version-inline">
    <code>{build.commit}</code>
    {build.dirty && <Badge tone="warning">{t.dirtyBuild}</Badge>}
  </span>
}

function relayPolicyStatus(node: NodeDetails, t: typeof networkCopy.en): { tone: BadgeTone; label: string } {
  if (node.state === 'disabled') {
    return { tone: 'neutral', label: policyConfirmed(node) ? t.admissions.disabled : t.disableUnconfirmed }
  }
  if (!servesRelay(node)) return { tone: 'neutral', label: t.stunOnly }
  return {
    tone: node.admission === 'accepting' ? 'good' : 'warning',
    label: t.admissions[node.admission],
  }
}

function RelayPolicyCell({ node }: { node: NodeDetails }) {
  const t = useCopy(networkCopy)
  const status = relayPolicyStatus(node, t)
  const access = node.anonymous ? t.anonymousAllowed : t.accountRequired
  return <><Badge tone={status.tone}>{status.label}</Badge>
    <small>{servesRelay(node) ? `${access} · v${node.policy_version}` : `v${node.policy_version}`}</small></>
}

function DirectoryStatus({ directory, listed, state }: { directory: DirectoryRevision; listed: boolean; state: NodeState }) {
  const t = useCopy(networkCopy)
  return <><Badge tone={listed ? STATE_TONES[state] : 'neutral'}>{listed ? t.states[state] : t.notListed}</Badge>
    <small>{t.directoryVersion(directory.generation, directory.serial)}</small></>
}

function Latest({ report, issues, children }: { report: LoadReport | null; issues: NodeIssue[]; children?: ReactNode }) {
  if (!report && !issues.length) return <>—</>
  return <>
    {report && <DateStamp millis={report.reported_at * 1000} />}
    {children}
    <NodeIssues issues={issues} interval={report?.interval} />
  </>
}

function NodeTable({ rows, directoryFor }: { rows: FleetSummary['rows']; directoryFor: (id: string) => DirectoryRevision }) {
  const t = useCopy(networkCopy)
  const columns = [t.nodeDetails, t.savedRelayPolicy, t.senderSlots, t.averageEgress, t.lastReport, t.directory, t.version]
  return <div className="table-wrap panel" role="region" aria-labelledby="node-heading" tabIndex={0}>
    <table className="nodes-table"><caption className="sr-only">{t.nodeTable}</caption>
      <thead><tr>{columns.map(title => <th scope="col" key={title}>{title}</th>)}</tr></thead>
      <tbody>{rows.map(({ node, listed, currentReport, senderPool, limitedPools, egress, issues, connectionRefusals }) => {
        const id = node.spec.node_key
        return <tr key={id}>
          <th scope="row"><a className="node-link" href={'#node/' + id}>
            <span className="row-icon"><Icon name="server" size={19} /></span>
            <span>{node.spec.alias}<small>{t.zones[node.spec.zone]} · <code>{id.slice(0, 8)}</code></small></span></a></th>
          <td data-label={t.savedRelayPolicy}><div><RelayPolicyCell node={node} /></div></td>
          <td data-label={t.senderSlots}><div>
            <SenderUsage slots={senderPool} />
            {senderPool && poolLimits(senderPool, node.anonymous && limitedPools.includes('senders'), t)
              .map(limit => <small key={limit}>{limit}</small>)}
          </div></td>
          <td data-label={t.averageEgress}><NodeEgress egress={egress} /></td>
          <td data-label={t.lastReport}><div>
            <Latest report={node.report} issues={issues}>
              {currentReport && servesRelay(node) && <small>{t.sessions(currentReport.load.active_sessions)} · {t.relayed} <Bytes value={currentReport.load.forwarded_bytes} /></small>}
            </Latest>
            {connectionRefusals && connectionRefusals.active.length > 0 &&
              <small><RefusalBreakdown counts={connectionRefusals.active} compact /></small>}
          </div></td>
          <td data-label={t.directory}><div><DirectoryStatus directory={directoryFor(id)} listed={listed} state={node.state} /></div></td>
          <td data-label={t.version}><div><NodeVersionCell build={node.report?.build} /></div></td>
        </tr>
      })}</tbody>
    </table>
  </div>
}

export function Nodes({ fleet, detail }: { fleet: Fleet; detail?: NodeView }) {
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  // Keep the operator's filter when stepping into a node and back.
  const [selected, select] = useState<NodeIssue | null>(null)
  const head = directoryHead(fleet.cache)
  if (detail) return <SelectedNode key={detail.id} head={head} detail={detail} />
  const { cache, loadMore, loading, error, pagingError } = fleet
  const { snapshot, listed, directoryFor } = visibleFleet(cache)
  const { entries: nodes, next_cursor: cursor } = snapshot.node_page
  const summary = summarizeNodes(nodes, listed)
  const visible = selected ? summary.rows.filter(row => row.issues.includes(selected)) : summary.rows
  const enroll = <a className="button" href="#enroll"><Icon name="plus" size={17} />{t.enroll}</a>
  return <div className="view"><div className="page-title fleet-title">
    <div className="fleet-heading">
      <h1 id="node-heading">{t.nodes}</h1>
      <small>{cache.invalidated && !error ? <span role="status">{t.updatingNodes}</span>
        : <>{t.snapshotReceived} <DateStamp millis={snapshot.receivedAt} seconds /></>}</small>
    </div>
    {nodes.length > 0 && enroll}</div>
    {error && <StaleSnapshot />}
    <FleetOverview summary={summary} snapshot={snapshot} head={head} />
    {nodes.length === 0 ? <div className="panel"><EmptyState icon="network" title={t.noNodes}>
      <p>{t.registerHint}</p>{enroll}</EmptyState></div>
      : <><div>
        <NodeFilters summary={summary} selected={selected} select={select} />
        {visible.length ? <NodeTable key={selected} rows={visible} directoryFor={directoryFor} />
          : <div className="panel padded" role="status">{t.noMatchingNodes}</div>}
      </div>
      <Notice feedback={pagingError} />
      {cursor && <div className="actions"><button type="button" className="secondary" disabled={loading || cache.invalidated}
        onClick={loadMore}>{loading ? shared.loadingMore : shared.loadMore}</button></div>}</>}
  </div>
}

function StaleSnapshot() {
  return <Notice feedback={{ kind: 'warning', message: message(networkCopy, 'snapshotStale') }} />
}

function SelectedNode({ detail, head }: { detail: NodeView; head: DirectoryRevision }) {
  const t = useCopy(networkCopy)
  const { snapshot, error, refresh, refreshing, api, policySaved, managed } = detail
  // A confirmed absence is a snapshot too. Only an unresolved lookup needs a blocking loader.
  const unresolved = snapshot === undefined
  return <div className="view"><BackLink href="#nodes">{t.backToNodes}</BackLink>
    <div className="section-title">
      <h1>{snapshot?.node.spec.alias ?? t.nodeDetails}</h1>
      {snapshot && head.kv_delivery.state !== 'delivered' && <div className="actions"><DirectoryBadges head={head} /></div>}
    </div>
    {unresolved && (error && !refreshing
      ? <ReadError error={error} retry={refresh} />
      : <p className="resource-loading" role="status"><Icon name="loader" />{t.loadingNode}</p>)}
    {!unresolved && error && <StaleSnapshot />}
    {snapshot === null && <div className="panel"><EmptyState icon="server" title={t.nodeNotFound} /></div>}
    {snapshot && <NodeDetail {...snapshot} api={api} policySaved={policySaved} managed={managed} />}
  </div>
}

function NodeSpecFacts({ spec }: { spec: NodeSpec }) {
  const t = useCopy(networkCopy)
  const services = spec.roles.map(role => role === 'stun' ? 'STUN' : t.publicRelay).join(', ')
  return <>
    <dt>{t.endpoint}</dt><dd>{spec.relay}</dd>
    <dt>{t.provider}</dt><dd>{spec.provider}</dd>
    <dt>{t.services}</dt><dd>{services}</dd>
    <dt>{t.capacity}</dt><dd>{spec.capacity_mbps}</dd>
  </>
}

type NodeDetailProps = NodeSnapshot & Pick<NodeView, 'api' | 'policySaved' | 'managed'>

function NodeDetail({ node, directory, api, policySaved, managed }: NodeDetailProps) {
  const { report, spec } = node
  const applied = reportedPolicyVersion(node)
  const t = useCopy(networkCopy)
  const action = useAction()
  const id = spec.node_key
  const hasRelay = servesRelay(node)
  const { issues, limitedPools, egress, interval, connectionRefusals } = nodeHealth(node)
  const relayPolicy = relayPolicyStatus(node, t)
  function change(change: PolicyChange) {
    void action.run(async () => {
      policySaved(await api.policy(node.key, change))
      return message(networkCopy, 'nodePolicySaved')
    })
  }
  return <>
    <div className="node-detail-grid"><section className="panel padded"><h2>{t.nodeDetails}</h2>
      <dl className="facts"><NodeSpecFacts spec={spec} />
        <dt>{t.region}</dt><dd>{spec.region}</dd><dt>{t.zone}</dt><dd>{t.zones[spec.zone]}</dd><dt>{t.publicKey}</dt><dd><code>{id}</code></dd>
        <dt>{t.directory}</dt><dd><DirectoryStatus directory={directory} listed={directory.listed} state={node.state} /></dd>
        <dt>{t.appliedPolicy}</dt><dd>{applied === null ? t.policyUnconfirmed : `v${applied}`} / v{node.policy_version}</dd>
        <dt>{t.lastReport}</dt><dd><Latest report={report} issues={issues.filter(issue => issue !== 'recentRefusals')} /></dd>
        {hasRelay && <>
          <dt>{t.averageEgress}</dt><dd><NodeEgress egress={egress} /></dd>
          <dt>{t.recentRefusals}</dt><dd>{interval
            ? t.intervalRefusals(interval.admission_refusals, interval.seconds)
            : <MissingMetric label={t.noInterval} />}</dd>
          <dt>{t.connectionRefusals}</dt><dd><RefusalBreakdown counts={connectionRefusals?.all} /></dd>
        </>}
        {report && <><dt>{t.runningVersion}</dt><dd><NodeVersionDetail build={report.build} /></dd>
          {report.load.relay_budget && <><dt>{t.relayBudget}</dt><dd><Bytes value={report.load.relay_budget.bytes} /> · {t.resetsDay(report.load.relay_budget.reset_day_utc)}</dd></>}
          <dt>{t.residentShares}</dt><dd>{report.load.resident_shares}</dd>
          {hasRelay && report.load.connections && <>
            <ConnectionPool label={t.senderConnections} pool={report.load.connections.senders}
              anonymous={node.anonymous} pressured={limitedPools.includes('senders')} />
            <ConnectionPool label={t.receiverConnections} pool={report.load.connections.receivers}
              anonymous={node.anonymous} pressured={limitedPools.includes('receivers')} />
            <ConnectionPool
              label={t.controlConnections}
              pool={report.load.connections.controls}
              pressured={limitedPools.includes('controls')}
              anonymous={node.anonymous}
              extra={report.load.connections.attempt_rate_refusals ? t.attemptRateRefusals(report.load.connections.attempt_rate_refusals) : undefined}
            />
            {report.load.connections.public && <PublicConnectionCeiling pool={report.load.connections.public} pressured={limitedPools.includes('public')} />}
          </>}
          <dt>{t.loadSnapshot} · <DateStamp millis={report.created_at * 1000} /></dt><dd>
          {t.sessions(report.load.active_sessions)} · {t.relayed} <Bytes value={report.load.forwarded_bytes} /> · {t.totalRefusals(report.load.admission_refusals)}</dd></>}
      </dl></section>
    <section className="panel padded"><div className="section-title"><h2>{t.savedNodePolicy}</h2><Badge>v{node.policy_version}</Badge></div>
      <div className="setting-row"><div><h3>{t.publicRelay}</h3><p>{relayPolicy.label}</p></div></div>
      {hasRelay && <div className="setting-row"><div><h3>{t.anonymousSharing}</h3><p>{node.anonymous ? t.allowed : t.accountRequired}</p></div>
        <button className="secondary" disabled={action.busy} onClick={() => change({ field: 'anonymous_sharing', value: !node.anonymous })}>
          {node.anonymous ? t.requireAccount : t.allowAnonymous}</button></div>}
      <Notice feedback={action.feedback} />
    </section></div>
    <FleetControls node={node} api={api} managed={managed} />
  </>
}
