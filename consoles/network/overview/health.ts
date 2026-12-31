import { SECONDS_PER_MINUTE } from '../duration.ts'
import type { FleetSummary } from '../fleet/health'
import type { DirectoryRevision, Publication } from '../model'
import { apiTraffic } from '../trends/api-traffic.ts'
import type { Activity } from '../trends/model'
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

// A single retry is weak evidence on a low-traffic route. Keep the failure
// visible for a full minute even when other requests succeed immediately.
const FOLLOW_UP_SUCCESSES = 2
const priority = { recent: 0, unconfirmed: 1, past: 2 }

function incidentState(minutesAgo: number, successes: number) {
  if (minutesAgo === 0) return 'recent'
  return successes >= FOLLOW_UP_SUCCESSES ? 'past' : 'unconfirmed'
}

function operationIncidents({ last_errors, sampled_at }: Activity) {
  return last_errors.map(error => {
    const minutesAgo = Math.floor((sampled_at - error.at) / SECONDS_PER_MINUTE)
    const state = incidentState(minutesAgo, error.subsequent_successes)
    return { ...error, minutesAgo, state } as const
  }).sort((a, b) => priority[a.state] - priority[b.state] || b.at - a.at)
}

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const incidents = stale ? [] : operationIncidents(activity)
  // An incomplete page can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)
  function snapshotQuality() {
    if (stale) return 'stale'
    if (complete && !relays) return 'noRelays'
    if (!complete || counts.awaitingReport || missingCounters || intervals?.sampledRelays !== relays) return 'incomplete'
  }
  const observation = snapshotQuality()

  function assess(): Assessment {
    if (stale) return { status: undefined }
    if (incidents[0]?.state === 'recent' || publicationIssue === 'expired'
      || regions.some(({ primary }) => !primary.confirmed && !primary.missing)) {
      return { status: 'error' }
    }
    if (incidents[0]?.state === 'unconfirmed' || (publicationIssue && publicationIssue !== 'publishing')
      || counts.heartbeatOverdue || counts.connectionPressure || counts.highEgress
      || counts.recentRefusals || counts.policySyncPending) return { status: 'warning' }
    if (observation) return { status: undefined }
    // Heartbeats can straddle a quiet UTC minute. Gaps limit what we can
    // say about client services without invalidating fresh node reports.
    const scope = api.client.requests > 0 && !missingClosedMinutes(activity.minutes) ? 'network' : 'nodes'
    return { status: 'success', scope }
  }
  return { ...assess(), observation, api, incidents, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
