import type {
  ConnectionLoad, ConnectionRefusals, LoadInterval, LoadReport, NodeBuild, NodeDetails, PoolLoad, PublicConnectionLoad, RelayNode, Zone,
} from '../model'

export function servesRelay(node: Pick<RelayNode, 'spec'>): boolean {
  return node.spec.roles.includes('relay')
}

// Reserved capacity can block new admissions before the physical pool fills.
// Refusals are cumulative and can also be caused by per-source limits.
function poolUnderPressure(pool: PoolLoad, anonymous: boolean): boolean {
  const threshold = anonymous ? Math.min(pool.anonymous_limit, pool.standard_limit) : pool.standard_limit
  return pool.in_use > 0 && pool.in_use >= threshold
}

function publicPoolUnderPressure(pool: PublicConnectionLoad): boolean {
  return pool.senders + pool.receivers >= pool.limit || (pool.sender_limit > 0 && pool.senders >= pool.sender_limit)
}

const pools = ['senders', 'receivers', 'controls'] as const
type Pool = typeof pools[number] | 'public'

const refusalKinds = [...pools, 'public', 'attempt_rate'] as const
export type RefusalCount = { kind: keyof ConnectionRefusals; count: number | null }

// A stable tie order keeps the leading categories consistent across refreshes.
export function rankedRefusals(counts: ConnectionRefusals, includePublic = counts.public !== undefined) {
  const all = refusalKinds
    .filter(kind => kind !== 'public' || includePublic)
    .map(kind => ({ kind, count: counts[kind] ?? null }))
    .sort((a, b) => (b.count ?? -1) - (a.count ?? -1))
  return { all, active: all.filter(r => r.count !== null && r.count > 0) }
}

function findLimitedPools(connections: ConnectionLoad, anonymous: boolean): Pool[] {
  const limitedPools: Pool[] = pools.filter(pool => poolUnderPressure(connections[pool], anonymous))
  if (connections.public && publicPoolUnderPressure(connections.public)) limitedPools.push('public')
  return limitedPools
}

export const nodeIssues = [
  'heartbeatOverdue', 'highEgress', 'connectionPressure', 'recentRefusals', 'awaitingReport', 'policySyncPending',
] as const
export type NodeIssue = typeof nodeIssues[number]

export const BITS_PER_MEGABIT = 1_000_000
// Match the authority's high-load duration threshold on unrounded interval rates.
export const HIGH_UTILIZATION = 0.8
export type RelayEgress = { bps: number; capacityMbps: number; utilization: number }
type Health = {
  currentReport: LoadReport | null
  policySynced: boolean
  senderPool: PoolLoad | null
  interval: LoadInterval | null
  connectionRefusals: ReturnType<typeof rankedRefusals> | null
  egress: RelayEgress | null
  issues: NodeIssue[]
  limitedPools: Pool[]
}

function relayEgress(node: NodeDetails, bps: number): RelayEgress {
  const capacityMbps = node.spec.capacity_mbps
  // Enrollment records sustainable capacity, not a hard ceiling.
  return { bps, capacityMbps, utilization: bps / (capacityMbps * BITS_PER_MEGABIT) }
}

// The relay reports zero until it has applied its first policy. A saved
// revision alone cannot confirm application, including after a disable.
export function reportedPolicyVersion(node: NodeDetails): number | null {
  const version = node.report?.load.applied_policy_version
  return version ? version : null
}

export function policyConfirmed(node: NodeDetails): boolean {
  return reportedPolicyVersion(node) === node.policy_version
}

export function nodeHealth(node: NodeDetails): Health {
  // Only the authority can judge heartbeat freshness on its receipt clock.
  const inactive = {
    currentReport: null, policySynced: false, senderPool: null, interval: null, connectionRefusals: null, egress: null, limitedPools: [],
  }
  if (node.state === 'disabled') return { ...inactive, issues: [] }
  if (!node.report) return { ...inactive, issues: ['awaitingReport'] }
  if (node.report_stale) return { ...inactive, issues: ['heartbeatOverdue'] }

  const { load } = node.report
  const relay = servesRelay(node)
  const interval = relay ? node.report.interval ?? null : null
  const egress = interval && relayEgress(node, interval.average_egress_bps)
  const connections = relay ? load.connections : undefined
  const connectionRefusals = connections && interval?.connection_refusals
    ? rankedRefusals(interval.connection_refusals, !!connections.public) : null
  const senderPool = connections?.senders ?? null
  const limitedPools = connections ? findLimitedPools(connections, node.anonymous) : []
  const issues: NodeIssue[] = []
  if (egress && egress.utilization > HIGH_UTILIZATION) issues.push('highEgress')
  if (limitedPools.length) issues.push('connectionPressure')
  // Either snapshot can see a refusal first. Only the independent admission
  // counter contributes to the fleet total.
  if (interval && (interval.admission_refusals > 0 || connectionRefusals?.active.length)) issues.push('recentRefusals')
  const policySynced = policyConfirmed(node)
  if (!policySynced) issues.push('policySyncPending')
  return { currentReport: node.report, policySynced, senderPool, interval, connectionRefusals, egress, issues, limitedPools }
}

function runningVersionKey(build: NodeBuild): string {
  // Release tags are optional even for identical clean source revisions.
  return `${build.commit}:${build.dirty ? 'dirty' : 'clean'}`
}

export type SenderSlots = Pick<PoolLoad, 'in_use' | 'limit'>

type RelayTotals = {
  relays: number
  load: { reportingRelays: number; sessions: number; residentShares: number } | null
  senderSlots: (SenderSlots & { reportingRelays: number }) | null
  intervals: { sampledRelays: number; bps: number; refusals: number } | null
}

function relayTotals(): RelayTotals {
  return { relays: 0, load: null, senderSlots: null, intervals: null }
}

// Existing sessions can outlive both a drain and a directory change.
function addTraffic(totals: RelayTotals, { currentReport, senderPool, interval }: Health) {
  totals.relays++
  if (!currentReport) return
  const load = totals.load ??= { reportingRelays: 0, sessions: 0, residentShares: 0 }
  load.reportingRelays++
  load.sessions += currentReport.load.active_sessions
  load.residentShares += currentReport.load.resident_shares

  // The listener may start after the first heartbeat. Only observed pools
  // contribute capacity, and admission thresholds apply to individual nodes.
  if (senderPool) {
    const slots = totals.senderSlots ??= { reportingRelays: 0, in_use: 0, limit: 0 }
    slots.reportingRelays++
    slots.in_use += senderPool.in_use
    slots.limit += senderPool.limit
  }

  // A first heartbeat has current sessions but no baseline for either delta.
  if (!interval) return
  const samples = totals.intervals ??= { sampledRelays: 0, bps: 0, refusals: 0 }
  samples.sampledRelays++
  samples.bps += interval.average_egress_bps
  samples.refusals += interval.admission_refusals
}

export type AdmissionCounts = { total: number; confirmed: number; missing: number }

type ZoneSummary = RelayTotals & { zone: Zone; primary: AdmissionCounts; canary: AdmissionCounts }

function zoneSummary(zone: Zone): ZoneSummary {
  return {
    zone, ...relayTotals(),
    primary: { total: 0, confirmed: 0, missing: 0 },
    canary: { total: 0, confirmed: 0, missing: 0 },
  }
}

type NodeRow = Health & { node: NodeDetails; listed: boolean }

function addAdmission(zone: ZoneSummary, { node, listed, currentReport, policySynced }: NodeRow) {
  // Keep drains in the denominator so the last relay leaving a zone remains visible.
  const tier = node.state === 'canary' ? zone.canary : zone.primary
  tier.total++
  if (!listed || node.state === 'draining' || node.admission !== 'accepting') return
  if (!currentReport) tier.missing++
  else if (policySynced) tier.confirmed++
}

export function summarizeNodes(nodes: NodeDetails[], directoryKeys: string[]) {
  const published = new Set(directoryKeys)
  const versions = new Set<string>()
  const counts: Record<NodeIssue, number> = {
    heartbeatOverdue: 0, highEgress: 0, connectionPressure: 0, recentRefusals: 0, awaitingReport: 0, policySyncPending: 0,
  }
  const totals = relayTotals()
  const zones: Record<Zone, ZoneSummary> = { cn: zoneSummary('cn'), global: zoneSummary('global') }
  let enabled = 0
  let fresh = 0
  let listedCount = 0
  const rows = nodes.map(node => ({ node, listed: published.has(node.spec.node_key), ...nodeHealth(node) }))
  for (const row of rows) {
    const { node, currentReport, issues } = row
    if (row.listed) listedCount++
    if (node.state === 'disabled') continue
    enabled++
    for (const issue of issues) counts[issue]++
    if (currentReport) {
      fresh++
      if (currentReport.build) versions.add(runningVersionKey(currentReport.build))
    }
    if (!servesRelay(node)) continue
    const zone = zones[node.spec.zone]
    addTraffic(totals, row)
    addTraffic(zone, row)
    addAdmission(zone, row)
  }
  return { rows, counts, listedCount, enabled, fresh, versionCount: versions.size, ...totals, zones: Object.values(zones) }
}

export type FleetSummary = ReturnType<typeof summarizeNodes>
