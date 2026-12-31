import { nodeIssues, type FleetSummary } from '../fleet/health.ts'
import type { DirectoryRevision, Publication } from '../model'
import { apiTraffic } from '../trends/api-traffic.ts'
import type { Activity } from '../trends/model'

type Observation = {
  summary: FleetSummary
  complete: boolean
  stale: boolean
  activity: Activity
  directory: Publication
  head: DirectoryRevision
}

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const { directory: cert, ticket } = directory.expiring_certificates
  const publicationIssue = head.kv_delivery.state !== 'delivered' || directory.validity !== 'current'
    || cert !== null || ticket !== null
  const api = apiTraffic(activity)
  const apiIssue = activity.total.server_errors > 0 || activity.total.rate_limited > 0
  // A page boundary can hide the only accepting relay in a region.
  const regions = complete ? zones.filter(zone => zone.relays > 0) : []
  const unavailable = regions.some(({ primary }) => !primary.confirmed && !primary.missing)
  const nodeIssue = nodeIssues.some(issue => issue !== 'awaitingReport' && counts[issue] > 0)
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)

  function status() {
    if (stale) return 'stale'
    if (publicationIssue || unavailable || nodeIssue || apiIssue) return 'attention'
    if (complete && !relays) return 'noRelays'
    if (!complete || counts.awaitingReport || intervals?.sampledRelays !== relays ||
        missingCounters || !activity.total.requests || activity.covered_seconds < activity.window_seconds) return 'incomplete'
    // A complete, quiet window still verifies node health, but says nothing about client endpoints.
    return api.client.requests ? 'normal' : 'idle'
  }
  return { status: status(), api, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
