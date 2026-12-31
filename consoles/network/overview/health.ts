import { SECONDS_PER_MINUTE } from '../duration.ts'
import { nodeIssues, type FleetSummary, type NodeIssue } from '../fleet/health.ts'
import type { DirectoryRevision, NodeSpec, Publication } from '../model'
import { apiTraffic } from '../trends/api-traffic.ts'
import type { Activity, LastOperationError } from '../trends/model'
import { missingClosedMinutes } from '../trends/sampling.ts'

type Observation = {
  summary: FleetSummary
  complete: boolean
  stale: boolean
  activity: Activity
  directory: Publication
  head: DirectoryRevision
}

type Assessment =
  | { status: 'success'; scope: 'nodes' | 'network' }
  | { status: 'error' | 'warning' | undefined }

function publicationHealth(directory: Publication, head: DirectoryRevision) {
  if (directory.validity === 'expired') return 'expired'
  const delivery = head.kv_delivery
  if (delivery.state === 'failed' || delivery.state === 'unavailable') return 'delivery'
  const { directory: cert, ticket } = directory.expiring_certificates
  if (directory.validity === 'expiring' || cert !== null || ticket !== null) return 'expiring'
  if (delivery.state === 'pending') return 'publishing'
}

export type OperationError = LastOperationError & { minutesAgo: number }
type CurrentIssue =
  | { kind: 'api'; error: OperationError }
  | { kind: 'node'; reason: NodeIssue; affected: NodeSpec | number }

function operationIssues({ last_errors, sampled_at }: Activity) {
  const pastErrors: OperationError[] = []
  const operations: CurrentIssue[] = []
  // Retries depend on traffic. A quiet operation should age out of the
  // current issues just as quickly as a busy one with successful retries.
  for (const failure of [...last_errors].sort((a, b) => b.at - a.at)) {
    const minutesAgo = Math.floor((sampled_at - failure.at) / SECONDS_PER_MINUTE)
    const error = { ...failure, minutesAgo }
    if (minutesAgo === 0) operations.push({ kind: 'api', error })
    else pastErrors.push(error)
  }
  // Keep bursts ahead of isolated errors, preserving recency for ties.
  pastErrors.sort((a, b) => b.count - a.count)
  return { operations, pastErrors }
}

function snapshotIssues({ counts, rows }: FleetSummary, activity: Activity) {
  const { operations, pastErrors } = operationIssues(activity)
  const nodes: CurrentIssue[] = []
  for (const reason of nodeIssues) {
    const count = counts[reason]
    if (!count) continue
    const only = count === 1 ? rows.find(row => row.issues.includes(reason))?.node.spec : undefined
    nodes.push({ kind: 'node', reason, affected: only ?? count })
  }
  // Keep both sources reachable before the fold during a widespread API outage.
  const issues = [...operations.slice(0, 1), ...nodes.slice(0, 1), ...operations.slice(1), ...nodes.slice(1)]
  return { issues, pastErrors }
}

function metricCoverage({ relays, rows, load, intervals }: FleetSummary, complete: boolean) {
  return {
    complete, relays, reporting: load?.reportingRelays ?? 0, sampled: intervals?.sampledRelays ?? 0,
    refusalSamples: rows.filter(row => row.connectionRefusals).length,
  }
}

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, relays, zones } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const { issues, pastErrors } = stale ? { issues: [], pastErrors: [] } : snapshotIssues(summary, activity)
  // An incomplete page can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  function snapshotQuality() {
    if (stale) return 'stale'
    if (complete && !relays) return 'noRelays'
    // One fresh heartbeat establishes liveness. Rates and refusal deltas need two comparable reports.
    if (!complete || counts.awaitingReport) return 'incomplete'
  }
  const observation = snapshotQuality()

  function assess(): Assessment {
    if (stale) return { status: undefined }
    if (issues.some(issue => issue.kind === 'api') || publicationIssue === 'expired'
      || regions.some(({ primary }) => !primary.confirmed && !primary.missing)) {
      return { status: 'error' }
    }
    if (issues.some(issue => issue.kind === 'node' && issue.reason !== 'awaitingReport')
      || (publicationIssue && publicationIssue !== 'publishing')) return { status: 'warning' }
    if (observation) return { status: undefined }
    // Aging out of the alert is not evidence of recovery. Fresh node reports
    // still stand on their own when the API window has failures or gaps.
    const cleanWindow = activity.total.server_errors === 0 && !missingClosedMinutes(activity.minutes)
    return { status: 'success', scope: api.client.requests > 0 && cleanWindow ? 'network' : 'nodes' }
  }
  return {
    ...assess(), observation, api, issues, pastErrors, regions, publicationIssue,
    coverage: metricCoverage(summary, complete),
  } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
