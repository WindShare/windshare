import type { FleetSummary } from '../fleet/health'
import type { DirectoryRevision, Publication } from '../model'
import { apiTraffic, failedSources } from '../trends/api-traffic.ts'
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

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const failures = failedSources(api)
  // A page boundary can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)
  const incomplete = !complete || counts.awaitingReport > 0 || intervals?.sampledRelays !== relays ||
    missingCounters || !activity.total.requests || activity.covered_seconds < activity.window_seconds

  function serviceIssue() {
    if (publicationIssue === 'expired') return publicationIssue
    if (regions.some(({ primary }) => !primary.confirmed && !primary.missing)) return 'noPrimary'
    if (failures.length === 1 && failures[0] === 'client') return 'clientErrors'
    if (failures.length === 1 && failures[0] === 'nodes') return 'reportErrors'
    if (failures.length) return 'apiErrors'
  }

  function operationalSignal() {
    if (publicationIssue === 'delivery') return publicationIssue
    if (counts.heartbeatOverdue) return 'overdue'
    if (counts.connectionPressure) return 'pressure'
    // A single interval cannot prove sustained load or the cause of a refusal.
    if (counts.highEgress) return 'highEgress'
    if (publicationIssue === 'expiring') return publicationIssue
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
  return { status, api, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
