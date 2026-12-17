import { useCallback } from 'react'
import { FleetControls } from './fleet/operations'
import { useAction, useResource } from '../ui/activity'
import { message } from '../ui/locale'
import { useCopy, useLocale } from '../ui/use-locale'
import { sharedCopy } from '../ui/locales'
import { networkCopy } from './locales'
import { BackLink, Badge, Bytes, DateStamp, EmptyState, Notice, ReadError } from '../ui/layout'
import { Icon, type IconName } from '../ui/Icon'
import type { AuthorityClient } from './api'
import { encode } from './identity'
import { servesRelay, type LoadReport, type NodeBuild, type NodeDetails, type NodePage, type NodeSpec, type NodeState, type PoolLoad, type PolicyChange, type PublicConnectionLoad, type Publication, type RelayNode } from './model'

type BadgeTone = 'neutral' | 'good' | 'warning' | 'info'

const SHORT_COMMIT_LENGTH = 8
const STATE_TONES = { canary: 'info', active: 'good', draining: 'warning', disabled: 'neutral' } as const

function runningVersionKey(build: NodeBuild): string {
  // Compare source revision and cleanliness rather than release-tag presence so
  // identical clean commits from release zips and commit-stamped builds match.
  return `${build.commit}:${build.dirty ? '1' : '0'}`
}

function distinctLiveVersionCount(nodes: NodeDetails[]): number {
  const versions = new Set<string>()
  for (const node of nodes) {
    if (node.state !== 'disabled' && node.report && !node.report_stale && node.report.build) {
      versions.add(runningVersionKey(node.report.build))
    }
  }
  return versions.size
}

function ConnectionPool({ label, pool, anonymous, extra }: {
  label: string; pool: PoolLoad; anonymous?: boolean; extra?: string
}) {
  const t = useCopy(networkCopy)
  const usage = `${pool.in_use} / ${pool.limit}`
  const showAnonymous = Boolean(anonymous) && pool.anonymous_limit < pool.authenticated_limit
  const threshold = showAnonymous ? pool.anonymous_limit : pool.authenticated_limit
  const pressured = pool.in_use > 0 && pool.in_use >= threshold
  const thresholds = showAnonymous
    ? `${t.anonymousLimit(pool.anonymous_limit)} · ${t.authenticatedLimit(pool.authenticated_limit)}`
    : t.authenticatedLimit(pool.authenticated_limit)
  // Expand global thresholds only under live pool pressure: cumulative or
  // per-source refusals can appear at low occupancy, while hover still exposes them.
  return <><dt>{label}</dt><dd title={thresholds}>
    {pressured ? <Badge tone="warning">{usage}</Badge> : usage}
    {pool.refusals > 0 ? ` · ${t.refusals(pool.refusals)}` : ''}
    {extra ? ` · ${extra}` : ''}
    {pressured && <small>{thresholds}</small>}
  </dd></>
}

function PublicConnectionCeiling({ pool }: { pool: PublicConnectionLoad }) {
  const t = useCopy(networkCopy)
  const total = pool.senders + pool.receivers
  const usage = `${total} / ${pool.limit}`
  const pressured = total >= pool.limit || (pool.sender_limit > 0 && pool.senders >= pool.sender_limit)
  return <><dt>{t.publicConnectionCeiling}</dt><dd>
    {pressured ? <Badge tone="warning">{usage}</Badge> : usage}
    {pool.refusals > 0 ? ` · ${t.refusals(pool.refusals)}` : ''}
    <small>{t.publicPoolBreakdown(pool.senders, pool.sender_limit, pool.receivers)}</small>
  </dd></>
}

function NodeVersionCell({ report }: { report: LoadReport | null }) {
  const t = useCopy(networkCopy)
  const build = report?.build
  if (!build) return <span title={report ? t.unreportedVersion : t.awaitingReport}>—</span>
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

function DirectoryStatus({ directory, id, state }: { directory: Publication; id: string; state: NodeState }) {
  const t = useCopy(networkCopy)
  const version = directory.keys.includes(id) ? t.directoryVersion(directory.generation, directory.serial) : t.notListed
  return <><Badge tone={STATE_TONES[state]}>{t.states[state]}</Badge>
    <small>{version}</small></>
}

function HeartbeatStatus({ node }: { node: NodeDetails }) {
  const t = useCopy(networkCopy)
  if (node.state === 'disabled' || !node.report) return null
  if (node.report_stale) return <Badge tone="danger">{t.offline}</Badge>
  return node.report.load.applied_policy_version < node.version ? <Badge tone="info">{t.policySyncPending}</Badge> : null
}

function Latest({ report }: { report: LoadReport | null }) {
  const t = useCopy(networkCopy)
  if (!report) return <span>{t.awaitingReport}</span>
  return <><DateStamp millis={report.reported_at * 1000} /><small>{t.sessions(report.load.active_sessions)} · {t.relayed} <Bytes value={report.load.forwarded_bytes} /></small></>
}

function NodeOverview({ nodes, complete, directory }: {
  nodes: NodeDetails[]; complete: boolean; directory: Publication
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const published = new Set(directory.keys)
  const listed = nodes.filter(node => published.has(encode(node.key))).length
  const metrics: { icon: IconName; label: string; value: number }[] = [
    { icon: 'server', label: complete ? t.enrolledCount : t.loadedNodes, value: nodes.length },
    { icon: 'clock', label: complete ? t.awaitingReport : t.loadedAwaitingReport, value: nodes.filter(node => !node.report).length },
    { icon: 'book', label: complete ? t.listedCount : t.loadedListed, value: listed },
  ]
  return <dl className="panel node-overview">{metrics.map(({ icon, label, value }) => <div key={icon}>
    <dt><span className="metric-icon"><Icon name={icon} /></span>{label}</dt>
    <dd>{value.toLocaleString(locale)}</dd>
  </div>)}</dl>
}

export function Nodes({ page, directory, loading, loadMore }: {
  page: NodePage; directory: Publication; loading: boolean; loadMore: () => void
}) {
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  const { entries: nodes, next_cursor: cursor } = page
  const complete = cursor === null
  const versionCount = distinctLiveVersionCount(nodes)
  const enroll = <a className="button" href="#enroll"><Icon name="plus" size={17} />{t.enroll}</a>
  return <div className="view"><div className="page-title"><h1 id="node-heading">{t.nodes}</h1>
    {nodes.length > 0 && enroll}</div>
    <div className="actions"><Badge>{t.directoryVersion(directory.generation, directory.serial)}</Badge>
      {versionCount > 1 && <Badge tone="info">{complete ? t.multipleVersions(versionCount) : t.multipleLoadedVersions(versionCount)}</Badge>}
      {directory.kv_sync_pending && <Badge tone="warning">{t.kvSyncPending}</Badge>}
      {directory.expiring_certificates.directory !== null && <Badge tone="warning">{t.directoryCertExpiry} · <DateStamp millis={directory.expiring_certificates.directory * 1000} /></Badge>}
      {directory.expiring_certificates.ticket !== null && <Badge tone="warning">{t.ticketCertExpiry} · <DateStamp millis={directory.expiring_certificates.ticket * 1000} /></Badge>}
    </div>
    {nodes.length === 0 ? <div className="panel"><EmptyState icon="network" title={t.noNodes}>
      <p>{t.registerHint}</p>{enroll}</EmptyState></div>
      : <><NodeOverview nodes={nodes} complete={complete} directory={directory} />
        <div className="table-wrap panel" role="region" aria-labelledby="node-heading" tabIndex={0}>
        <table className="nodes-table"><caption className="sr-only">{t.nodeTable}</caption>
          <thead><tr>{[t.nodeDetails, t.savedRelayPolicy, t.lastReport, t.directory, t.version].map(title => <th scope="col" key={title}>{title}</th>)}</tr></thead>
          <tbody>{nodes.map(node => {
            const id = encode(node.key)
            return <tr key={id}>
              <th scope="row"><a className="node-link" href={'#node/' + id}>
                <span className="row-icon"><Icon name="server" size={19} /></span>
                <span>{node.spec.alias}<small>{t.zones[node.spec.zone]} · <code>{id.slice(0, 8)}</code></small></span></a></th>
              <td data-label={t.savedRelayPolicy}><div><RelayPolicyCell node={node} /></div></td>
              <td data-label={t.lastReport}><div><Latest report={node.report} /><HeartbeatStatus node={node} /></div></td>
              <td data-label={t.directory}><div><DirectoryStatus directory={directory} id={id} state={node.state} /></div></td>
              <td data-label={t.version}><div><NodeVersionCell report={node.report} /></div></td>
            </tr>
          })}</tbody>
        </table>
      </div>
      {cursor && <div className="actions"><button type="button" className="secondary" disabled={loading}
        onClick={loadMore}>{loading ? shared.loadingMore : shared.loadMore}</button></div>}</>}
  </div>
}

type NodeDetailActions = { refresh: () => Promise<void>; directory: Publication; api: AuthorityClient; saved: (node: NodeDetails) => void }

export function LookupNode({ id, api, directory, saved, refresh }: NodeDetailActions & { id: string }) {
  const t = useCopy(networkCopy)
  const read = useCallback((signal: AbortSignal) => api.node(id, signal), [api, id])
  const resource = useResource(read)
  const node = resource.value
  if (node) return <NodeDetail node={node} api={api} directory={directory} refresh={refresh} saved={next => {
    resource.update(() => next)
    saved(next)
  }} />
  return <div className="view"><BackLink href="#nodes">{t.backToNodes}</BackLink><h1>{t.nodeDetails}</h1>
    <ReadError error={resource.error} retry={resource.retry} />
    {resource.busy && <p className="resource-loading" role="status"><Icon name="loader" />{t.loadingNode}</p>}
    {node === null && <div className="panel"><EmptyState icon="server" title={t.nodeNotFound} /></div>}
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

export function NodeDetail({ node, directory, api, saved, refresh }: NodeDetailActions & { node: NodeDetails }) {
  const { report, spec } = node
  const t = useCopy(networkCopy)
  const action = useAction()
  const id = encode(node.key)
  const hasRelay = servesRelay(node)
  const relayPolicy = relayPolicyStatus(node, t)
  function change(change: PolicyChange) {
    void action.run(async () => {
      saved(await api.policy(node.key, change))
      return message(networkCopy, 'nodePolicySaved')
    })
  }
  return <div className="view"><BackLink href="#nodes">{t.backToNodes}</BackLink>
    <h1>{spec.alias}</h1>
    <div className="node-detail-grid"><section className="panel padded"><h2>{t.nodeDetails}</h2>
      <dl className="facts"><NodeSpecFacts spec={spec} />
        <dt>{t.region}</dt><dd>{spec.region}</dd><dt>{t.zone}</dt><dd>{t.zones[spec.zone]}</dd><dt>{t.publicKey}</dt><dd><code>{id}</code></dd>
        <dt>{t.directory}</dt><dd><DirectoryStatus directory={directory} id={id} state={node.state} /></dd>
        <dt>{t.lastReport}</dt><dd>{report ? <DateStamp millis={report.reported_at * 1000} /> : t.awaitingReport} <HeartbeatStatus node={node} /></dd>
        {report && <><dt>{t.runningVersion}</dt><dd><NodeVersionDetail build={report.build} /></dd>
          {report.load.relay_budget && <><dt>{t.relayBudget}</dt><dd><Bytes value={report.load.relay_budget.bytes} /> · {t.resetsDay(report.load.relay_budget.reset_day_utc)}</dd></>}
          <dt>{t.appliedPolicy}</dt><dd>v{report.load.applied_policy_version} / v{node.version}</dd>
          <dt>{t.residentShares}</dt><dd>{report.load.resident_shares}</dd>
          {hasRelay && report.load.connections && <>
            <ConnectionPool label={t.senderConnections} pool={report.load.connections.senders} anonymous={node.anonymous} />
            <ConnectionPool label={t.receiverConnections} pool={report.load.connections.receivers} anonymous={node.anonymous} />
            <ConnectionPool
              label={t.controlConnections}
              pool={report.load.connections.controls}
              anonymous={node.anonymous}
              extra={report.load.connections.attempt_rate_refusals ? t.attemptRateRefusals(report.load.connections.attempt_rate_refusals) : undefined}
            />
            {report.load.connections.public && <PublicConnectionCeiling pool={report.load.connections.public} />}
          </>}
          <dt>{t.loadSnapshot} · <DateStamp millis={report.created_at * 1000} /></dt><dd>
          {t.sessions(report.load.active_sessions)} · {t.relayed} <Bytes value={report.load.forwarded_bytes} /> · {report.load.connections ? t.totalRefusals(report.load.admission_refusals) : t.refusals(report.load.admission_refusals)}</dd></>}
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
