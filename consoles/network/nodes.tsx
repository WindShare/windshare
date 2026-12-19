import { useCallback, useState, type ReactNode } from 'react'
import { nodeHealth, servesRelay, summarizeNodes, type FleetSummary, type NodeIssue } from './fleet/health'
import { FleetOverview, NodeFilters, NodeIssues } from './fleet/overview'
import { useMonitor } from './fleet/use-monitor'
import { FleetControls } from './fleet/operations'
import { DeliveryStatus } from './fleet/service'
import { MissingMetric, NodeEgress } from './fleet/metrics'
import { useAction, useResource } from '../ui/activity'
import { message } from '../ui/locale'
import { useCopy } from '../ui/use-locale'
import { sharedCopy } from '../ui/locales'
import { networkCopy } from './locales'
import { BackLink, Badge, Bytes, DateStamp, EmptyState, Notice, ReadError } from '../ui/layout'
import { Icon } from '../ui/Icon'
import type { AuthorityClient } from './api'
import type { DirectoryRevision, LoadReport, NodeBuild, NodeSnapshot, NodeSpec, NodeState, PoolLoad, PolicyChange, PublicConnectionLoad, Publication, ReceivedSnapshot, RelayNode } from './model'

type BadgeTone = 'neutral' | 'good' | 'warning' | 'info'

const SHORT_COMMIT_LENGTH = 8
const STATE_TONES = { canary: 'info', active: 'good', draining: 'warning', disabled: 'neutral' } as const

function ConnectionPool({ label, pool, anonymous, pressured, extra }: {
  label: string; pool: PoolLoad; anonymous: boolean; pressured: boolean; extra?: string
}) {
  const t = useCopy(networkCopy)
  const usage = `${pool.in_use} / ${pool.limit}`
  const showAnonymous = anonymous && pool.anonymous_limit < pool.authenticated_limit
  const thresholds = showAnonymous
    ? `${t.anonymousLimit(pool.anonymous_limit)} · ${t.authenticatedLimit(pool.authenticated_limit)}`
    : t.authenticatedLimit(pool.authenticated_limit)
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

function relayPolicyStatus(node: RelayNode, t: typeof networkCopy.en): { tone: BadgeTone; label: string } {
  if (servesRelay(node)) {
    return {
      tone: node.admission === 'accepting' ? 'good' : 'warning',
      label: t.admissions[node.admission],
    }
  }
  if (node.state === 'disabled') return { tone: 'warning', label: t.admissions.disabled }
  return { tone: 'neutral', label: t.stunOnly }
}

function RelayPolicyCell({ node }: { node: RelayNode }) {
  const t = useCopy(networkCopy)
  const status = relayPolicyStatus(node, t)
  const access = node.anonymous ? t.anonymousAllowed : t.accountRequired
  return <><Badge tone={status.tone}>{status.label}</Badge>
    <small>{servesRelay(node) ? `${access} · v${node.version}` : `v${node.version}`}</small></>
}

function DirectoryStatus({ directory, listed, state }: { directory: DirectoryRevision; listed: boolean; state: NodeState }) {
  const t = useCopy(networkCopy)
  const version = listed ? t.directoryVersion(directory.generation, directory.serial) : t.notListed
  return <><Badge tone={STATE_TONES[state]}>{t.states[state]}</Badge>
    <small>{version}</small></>
}

function Latest({ report, issues, children }: { report: LoadReport | null; issues: NodeIssue[]; children?: ReactNode }) {
  if (!report && !issues.length) return <>—</>
  return <>
    {report && <DateStamp millis={report.reported_at * 1000} />}
    {children}
    <NodeIssues issues={issues} interval={report?.interval} />
  </>
}

function NodeTable({ rows, directory }: { rows: FleetSummary['rows']; directory: Publication }) {
  const t = useCopy(networkCopy)
  return <div className="table-wrap panel" role="region" aria-labelledby="node-heading" tabIndex={0}>
    <table className="nodes-table"><caption className="sr-only">{t.nodeTable}</caption>
      <thead><tr>{[t.nodeDetails, t.savedRelayPolicy, t.averageEgress, t.lastReport, t.directory, t.version].map(title => <th scope="col" key={title}>{title}</th>)}</tr></thead>
      <tbody>{rows.map(({ node, listed, currentReport, egress, issues }) => {
        const id = node.spec.node_key
        return <tr key={id}>
          <th scope="row"><a className="node-link" href={'#node/' + id}>
            <span className="row-icon"><Icon name="server" size={19} /></span>
            <span>{node.spec.alias}<small>{t.zones[node.spec.zone]} · <code>{id.slice(0, 8)}</code></small></span></a></th>
          <td data-label={t.savedRelayPolicy}><div><RelayPolicyCell node={node} /></div></td>
          <td data-label={t.averageEgress}><NodeEgress egress={egress} /></td>
          <td data-label={t.lastReport}><div><Latest report={node.report} issues={issues}>
            {currentReport && servesRelay(node) && <small>{t.sessions(currentReport.load.active_sessions)} · {t.relayed} <Bytes value={currentReport.load.forwarded_bytes} /></small>}
          </Latest></div></td>
          <td data-label={t.directory}><div><DirectoryStatus directory={directory} listed={listed} state={node.state} /></div></td>
          <td data-label={t.version}><div><NodeVersionCell build={node.report?.build} /></div></td>
        </tr>
      })}</tbody>
    </table>
  </div>
}

type NodeActions = { refresh: () => Promise<void>; api: AuthorityClient; saved: (next: NodeSnapshot) => void }

export function Nodes({ snapshot, detail, stale, loading, loadMore }: {
  snapshot: ReceivedSnapshot; detail?: NodeActions & { id: string; revision: number }
  stale: boolean; loading: boolean; loadMore: () => void
}) {
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  const { node_page: page, directory } = snapshot
  const { entries: nodes, next_cursor: cursor } = page
  // Keep the operator's filter when stepping into a node and back.
  const [selected, select] = useState<NodeIssue | null>(null)
  if (detail) {
    const cached = nodes.find(entry => entry.spec.node_key === detail.id)
    const actions = { ...detail, refreshing: loading }
    return cached ? <NodeDetail key={detail.id} node={cached}
      directory={{ ...directory, listed: directory.keys.includes(detail.id) }} {...actions} />
      : <LookupNode key={detail.id + ':' + detail.revision} {...actions} />
  }
  const summary = summarizeNodes(nodes, directory.keys)
  const visible = selected ? summary.rows.filter(row => row.issues.includes(selected)) : summary.rows
  const enroll = <a className="button" href="#enroll"><Icon name="plus" size={17} />{t.enroll}</a>
  return <div className="view"><div className="page-title fleet-title">
    <div className="fleet-heading">
      <h1 id="node-heading">{t.nodes}</h1>
      <small>{t.snapshotReceived} <DateStamp millis={snapshot.receivedAt} seconds /></small>
    </div>
    {nodes.length > 0 && enroll}</div>
    {stale && <Notice feedback={{ kind: 'warning', message: message(networkCopy, 'snapshotStale') }} />}
    <FleetOverview summary={summary} snapshot={snapshot} />
    {nodes.length === 0 ? <div className="panel"><EmptyState icon="network" title={t.noNodes}>
      <p>{t.registerHint}</p>{enroll}</EmptyState></div>
      : <><div>
        <NodeFilters summary={summary} selected={selected} select={select} />
        {visible.length ? <NodeTable key={selected} rows={visible} directory={directory} />
          : <div className="panel padded" role="status">{t.noMatchingNodes}</div>}
      </div>
      {cursor && <div className="actions"><button type="button" className="secondary" disabled={loading}
        onClick={loadMore}>{loading ? shared.loadingMore : shared.loadMore}</button></div>}</>}
  </div>
}

type NodeDetailActions = NodeActions & { refreshing: boolean }

function LookupNode({ id, api, saved, refresh, refreshing }: NodeDetailActions & { id: string }) {
  const t = useCopy(networkCopy)
  const read = useCallback((signal: AbortSignal) => api.node(id, signal), [api, id])
  const resource = useResource(read)
  const snapshot = resource.value
  if (snapshot) return <NodeDetail {...snapshot} api={api} refreshing={refreshing} refresh={refresh} saved={next => {
    resource.update(() => next)
    saved(next)
  }} />
  return <div className="view"><BackLink href="#nodes">{t.backToNodes}</BackLink><h1>{t.nodeDetails}</h1>
    <ReadError error={resource.error} retry={resource.retry} />
    {resource.busy && <p className="resource-loading" role="status"><Icon name="loader" />{t.loadingNode}</p>}
    {snapshot === null && <div className="panel"><EmptyState icon="server" title={t.nodeNotFound} /></div>}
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

function NodeDetail({ node, directory, api, saved, refresh, refreshing }: NodeDetailActions & NodeSnapshot) {
  const { report, spec } = node
  const t = useCopy(networkCopy)
  const action = useAction()
  const id = spec.node_key
  const { stale } = useMonitor({
    source: node, enabled: !refreshing && !action.busy,
    read: signal => api.node(id, signal),
    accept: next => {
      // A new revision can change other entries too. Only merge delivery for the same head.
      if (!next || next.directory.digest !== directory.digest || next.node.state !== node.state) void refresh()
      else saved(next)
    },
  })
  const hasRelay = servesRelay(node)
  const { issues, limitedPools, egress, interval } = nodeHealth(node)
  const relayPolicy = relayPolicyStatus(node, t)
  function change(change: PolicyChange) {
    void action.run(async () => {
      saved({ node: await api.policy(node.key, change), directory })
      return message(networkCopy, 'nodePolicySaved')
    })
  }
  return <div className="view"><BackLink href="#nodes">{t.backToNodes}</BackLink>
    <h1>{spec.alias}</h1>
    {stale && <Notice feedback={{ kind: 'warning', message: message(networkCopy, 'snapshotStale') }} />}
    <div className="node-detail-grid"><section className="panel padded"><h2>{t.nodeDetails}</h2>
      <dl className="facts"><NodeSpecFacts spec={spec} />
        <dt>{t.region}</dt><dd>{spec.region}</dd><dt>{t.zone}</dt><dd>{t.zones[spec.zone]}</dd><dt>{t.publicKey}</dt><dd><code>{id}</code></dd>
        <dt>{t.directory}</dt><dd>
          <DirectoryStatus directory={directory} listed={directory.listed} state={node.state} />
          <DeliveryStatus delivery={directory.kv_delivery} />
        </dd>
        <dt>{t.lastReport}</dt><dd><Latest report={report} issues={issues.filter(issue => issue !== 'recentRefusals')} /></dd>
        {hasRelay && <>
          <dt>{t.averageEgress}</dt><dd><NodeEgress egress={egress} /></dd>
          <dt>{t.recentRefusals}</dt><dd>{interval
            ? t.intervalRefusals(interval.admission_refusals, interval.seconds)
            : <MissingMetric label={t.noInterval} />}</dd>
        </>}
        {report && <><dt>{t.runningVersion}</dt><dd><NodeVersionDetail build={report.build} /></dd>
          {report.load.relay_budget && <><dt>{t.relayBudget}</dt><dd><Bytes value={report.load.relay_budget.bytes} /> · {t.resetsDay(report.load.relay_budget.reset_day_utc)}</dd></>}
          <dt>{t.appliedPolicy}</dt><dd>v{report.load.applied_policy_version} / v{node.version}</dd>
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
    <section className="panel padded"><div className="section-title"><h2>{t.savedNodePolicy}</h2><Badge>v{node.version}</Badge></div>
      <div className="setting-row"><div><h3>{t.publicRelay}</h3><p>{relayPolicy.label}</p></div></div>
      {hasRelay && <div className="setting-row"><div><h3>{t.anonymousSharing}</h3><p>{node.anonymous ? t.allowed : t.accountRequired}</p></div>
        <button className="secondary" disabled={action.busy} onClick={() => change({ field: 'anonymous_sharing', value: !node.anonymous })}>
          {node.anonymous ? t.requireAccount : t.allowAnonymous}</button></div>}
      <Notice feedback={action.feedback} />
    </section></div>
    <FleetControls node={node} api={api} refresh={refresh} />
  </div>
}
