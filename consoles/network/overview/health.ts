import { SECONDS_PER_MINUTE } from '../duration.ts'
import { nodeIssues, type FleetSummary, type NodeIssue } from '../fleet/health.ts'
import type { DirectoryRevision, NodeSpec, Publication } from '../model'
import { apiTraffic } from '../trends/api-traffic.ts'
import type { Activity, LastOperationError } from '../trends/model'
import { missingClosedMinutes } from '../trends/series.ts'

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
  | { kind: 'api'; state: 'recent' | 'unconfirmed'; error: OperationError }
  | { kind: 'node'; reason: NodeIssue; affected: NodeSpec | number }

// A single retry is weak evidence on a low-traffic route. Keep the failure
// visible for a full minute even when other requests succeed immediately.
const FOLLOW_UP_SUCCESSES = 2

function operationIssues({ last_errors, sampled_at }: Activity) {
  const pastErrors: OperationError[] = []
  const operations: CurrentIssue[] = []
  for (const failure of [...last_errors].sort((a, b) => b.at - a.at)) {
    const minutesAgo = Math.floor((sampled_at - failure.at) / SECONDS_PER_MINUTE)
    const error = { ...failure, minutesAgo }
    if (minutesAgo === 0) {
      operations.push({ kind: 'api', state: 'recent', error })
    } else if (failure.subsequent_successes < FOLLOW_UP_SUCCESSES) {
      operations.push({ kind: 'api', state: 'unconfirmed', error })
    } else {
      pastErrors.push(error)
    }
  }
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

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const { issues, pastErrors } = stale ? { issues: [], pastErrors: [] } : snapshotIssues(summary, activity)
  // An incomplete page can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)
  const coverage = {
    complete, missingCounters, relays,
    reporting: summary.load?.reportingRelays ?? 0, sampled: intervals?.sampledRelays ?? 0,
  }
  function snapshotQuality() {
    if (stale) return 'stale'
    if (complete && !relays) return 'noRelays'
    if (!complete || counts.awaitingReport || missingCounters || coverage.sampled !== relays) return 'incomplete'
  }
  const observation = snapshotQuality()

  function assess(): Assessment {
    if (stale) return { status: undefined }
    if (issues.some(issue => issue.kind === 'api' && issue.state === 'recent') || publicationIssue === 'expired'
      || regions.some(({ primary }) => !primary.confirmed && !primary.missing)) {
      return { status: 'error' }
    }
    if (issues.some(issue => issue.kind === 'api' || issue.reason !== 'awaitingReport')
      || (publicationIssue && publicationIssue !== 'publishing')) return { status: 'warning' }
    if (observation) return { status: undefined }
    // Heartbeats can straddle a quiet UTC minute. Gaps limit what we can
    // say about client services without invalidating fresh node reports.
    const scope = api.client.requests > 0 && !missingClosedMinutes(activity.minutes) ? 'network' : 'nodes'
    return { status: 'success', scope }
  }
  return { ...assess(), observation, api, issues, pastErrors, regions, publicationIssue, coverage } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
