import { nodeIssues, type FleetSummary } from '../fleet/health.ts'
import type { DirectoryRevision, Publication } from '../model'
import type { Activity } from '../trends/model'

type Observation = {
  summary: FleetSummary
  complete: boolean
  stale: boolean
  activity: Activity
  directory: Publication
  head: DirectoryRevision
}

function apiStatus({ total, covered_seconds, window_seconds }: Activity) {
  if (total.server_errors || total.rate_limited) return 'incidents'
  if (!total.requests) return 'idle'
  return covered_seconds < window_seconds ? 'collecting' : 'normal'
}

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const { directory: cert, ticket } = directory.expiring_certificates
  const publicationIssue = head.kv_delivery.state !== 'delivered' || directory.validity !== 'current'
    || cert !== null || ticket !== null
  const api = stale ? 'stale' : apiStatus(activity)
  // A page boundary can hide the only accepting relay in a region.
  const regions = complete ? zones.filter(zone => zone.relays > 0) : []
  const unavailable = regions.some(({ primary }) => !primary.confirmed && !primary.missing)
  const nodeIssue = nodeIssues.some(issue => issue !== 'awaitingReport' && counts[issue] > 0)
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)

  function status() {
    if (stale) return 'stale'
    if (publicationIssue || unavailable || nodeIssue || api === 'incidents') return 'attention'
    if (complete && !relays) return 'noRelays'
    if (!complete || counts.awaitingReport || intervals?.sampledRelays !== relays ||
        missingCounters || api !== 'normal') return 'incomplete'
    return 'normal'
  }
  return { status: status(), api, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
