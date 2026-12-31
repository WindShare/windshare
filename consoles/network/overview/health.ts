import { SECONDS_PER_MINUTE } from '../duration.ts'
import type { FleetSummary } from '../fleet/health'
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

function publicationHealth(directory: Publication, head: DirectoryRevision) {
  if (directory.validity === 'expired') return 'expired'
  const delivery = head.kv_delivery
  if (delivery.state === 'failed' || delivery.state === 'unavailable') return 'delivery'
  const { directory: cert, ticket } = directory.expiring_certificates
  if (directory.validity === 'expiring' || cert !== null || ticket !== null) return 'expiring'
  if (delivery.state === 'pending') return 'publishing'
}

// Busy operations can interleave successes and failures. Keep the last minute
// visible even on a busy route, and don't let a lone retry clear a quiet one.
const MIN_FOLLOW_UP_SUCCESSES = 2
const priority = { recent: 0, unconfirmed: 1, past: 2 }

function incidentState(minutesAgo: number, successes: number) {
  if (minutesAgo === 0) return 'recent'
  return successes < MIN_FOLLOW_UP_SUCCESSES ? 'unconfirmed' : 'past'
}

function operationIncidents({ sampled_at, last_errors }: Activity) {
  return last_errors.map(error => {
    const minutesAgo = Math.floor((sampled_at - error.at) / SECONDS_PER_MINUTE)
    return { ...error, state: incidentState(minutesAgo, error.subsequent_successes), minutesAgo } as const
  }).sort((a, b) => priority[a.state] - priority[b.state] || b.at - a.at)
}

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const incidents = stale ? [] : operationIncidents(activity)
  // A page boundary can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)
  const incomplete = !complete || counts.awaitingReport > 0 || intervals?.sampledRelays !== relays ||
    missingCounters || !activity.total.requests || activity.covered_seconds < activity.window_seconds

  function serviceIssue() {
    if (publicationIssue === 'expired') return publicationIssue
    if (regions.some(({ primary }) => !primary.confirmed && !primary.missing)) return 'noPrimary'
    if (incidents.some(incident => incident.state === 'recent')) return 'apiErrors'
  }

  function operationalSignal() {
    if (publicationIssue === 'delivery') return publicationIssue
    if (counts.heartbeatOverdue) return 'overdue'
    if (counts.connectionPressure) return 'pressure'
    // A single interval cannot prove sustained load or the cause of a refusal.
    if (counts.highEgress) return 'highEgress'
    if (publicationIssue === 'expiring') return publicationIssue
    if (incidents.some(incident => incident.state === 'unconfirmed')) return 'apiUnconfirmed'
    if (counts.recentRefusals) return 'refusals'
    if (publicationIssue) return publicationIssue
    if (counts.policySyncPending) return 'syncing'
  }

  function observationStatus() {
    if (complete && !relays) return 'noRelays'
    if (incomplete) return 'incomplete'
    // A complete, quiet window still verifies node health, but says nothing about client endpoints.
    return api.client.requests ? 'normal' : 'idle'
  }

  // Partial coverage can still prove failures. An outdated snapshot cannot
  // establish the current state of any service.
  const status = stale ? 'stale' : serviceIssue() ?? operationalSignal() ?? observationStatus()
  return { status, api, incidents, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
