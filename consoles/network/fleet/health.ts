import type { ConnectionLoad, LoadInterval, LoadReport, NodeBuild, NodeDetails, PoolLoad, PublicConnectionLoad, RelayNode } from '../model'

export function servesRelay(node: Pick<RelayNode, 'spec'>): boolean {
  return node.spec.roles.includes('relay')
}

// Reserved capacity can block new admissions before the physical pool fills.
// Refusals are cumulative and can also be caused by per-source limits.
function poolUnderPressure(pool: PoolLoad, anonymous: boolean): boolean {
  const threshold = anonymous ? Math.min(pool.anonymous_limit, pool.authenticated_limit) : pool.authenticated_limit
  return pool.in_use > 0 && pool.in_use >= threshold
}

function publicPoolUnderPressure(pool: PublicConnectionLoad): boolean {
  return pool.senders + pool.receivers >= pool.limit || (pool.sender_limit > 0 && pool.senders >= pool.sender_limit)
}

const pools = ['senders', 'receivers', 'controls'] as const
type Pool = typeof pools[number] | 'public'

function findLimitedPools(connections: ConnectionLoad, anonymous: boolean): Pool[] {
  const limitedPools: Pool[] = pools.filter(pool => poolUnderPressure(connections[pool], anonymous))
  if (connections.public && publicPoolUnderPressure(connections.public)) limitedPools.push('public')
  return limitedPools
}

export type NodeIssue = 'heartbeatOverdue' | 'connectionPressure' | 'recentRefusals' | 'awaitingReport' | 'policySyncPending'
export const BITS_PER_MEGABIT = 1_000_000
export type RelayEgress = { bps: number; capacityMbps: number; utilization: number }
type Health = {
  currentReport: LoadReport | null
  interval: LoadInterval | null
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
  const inactive = { currentReport: null, interval: null, egress: null, limitedPools: [] }
  if (node.state === 'disabled') return { ...inactive, issues: [] }
  if (!node.report) return { ...inactive, issues: ['awaitingReport'] }
  if (node.report_stale) return { ...inactive, issues: ['heartbeatOverdue'] }

  const { load } = node.report
  const relay = servesRelay(node)
  const interval = relay ? node.report.interval ?? null : null
  const egress = interval && relayEgress(node, interval.average_egress_bps)
  const limitedPools = relay && load.connections ? findLimitedPools(load.connections, node.anonymous) : []
  const issues: NodeIssue[] = []
  if (limitedPools.length) issues.push('connectionPressure')
  if (interval && interval.admission_refusals > 0) issues.push('recentRefusals')
  if (!policyConfirmed(node)) issues.push('policySyncPending')
  return { currentReport: node.report, interval, egress, issues, limitedPools }
}

function runningVersionKey(build: NodeBuild): string {
  // Release tags are optional even for identical clean source revisions.
  return `${build.commit}:${build.dirty ? 'dirty' : 'clean'}`
}

export function summarizeNodes(nodes: NodeDetails[], directoryKeys: string[]) {
  const published = new Set(directoryKeys)
  const versions = new Set<string>()
  const counts: Record<NodeIssue, number> = {
    heartbeatOverdue: 0, connectionPressure: 0, recentRefusals: 0, awaitingReport: 0, policySyncPending: 0,
  }
  let enabled = 0
  let fresh = 0
  let relays = 0
  let reportingRelays = 0
  let bandwidth: { bps: number; sampledRelays: number } | null = null
  let totals: { sessions: number; residentShares: number } | null = null
  const rows = nodes.map(node => ({ node, listed: published.has(node.spec.node_key), ...nodeHealth(node) }))
  const listedCount = rows.filter(row => row.listed).length
  for (const { node, currentReport, issues, egress } of rows) {
    if (node.state === 'disabled') continue
    enabled++
    const relay = servesRelay(node)
    if (relay) relays++
    for (const issue of issues) counts[issue]++
    if (!currentReport) continue
    fresh++
    const { build, load } = currentReport
    if (build) versions.add(runningVersionKey(build))
    // Draining relays still serve existing sessions. Shares are node-local records.
    if (relay) {
      reportingRelays++
      totals ??= { sessions: 0, residentShares: 0 }
      totals.sessions += load.active_sessions
      totals.residentShares += load.resident_shares
    }
    // A first heartbeat reports current sessions but cannot establish a rate.
    if (egress) {
      bandwidth ??= { bps: 0, sampledRelays: 0 }
      bandwidth.bps += egress.bps
      bandwidth.sampledRelays++
    }
  }
  return {
    rows, counts, listedCount, enabled, fresh, relays, reportingRelays, versionCount: versions.size,
    load: totals, bandwidth,
  }
}

export type FleetSummary = ReturnType<typeof summarizeNodes>
