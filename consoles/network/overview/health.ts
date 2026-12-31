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

export function currentHealth({ summary, complete, stale, activity, directory, head }: Observation) {
  const { counts, intervals, relays, zones, rows } = summary
  const publicationIssue = publicationHealth(directory, head)
  const api = apiTraffic([activity])
  const incidents = stale ? [] : activity.last_errors.map(error => ({
    ...error, minutesAgo: Math.floor((activity.sampled_at - error.at) / SECONDS_PER_MINUTE),
  })).sort((a, b) => b.at - a.at)
  // An incomplete page can hide the only accepting relay in a region.
  const regions = complete && !stale ? zones.filter(zone => zone.relays > 0) : []
  const missingCounters = rows.some(row => row.interval && !row.connectionRefusals)
  function dataQuality() {
    if (stale) return 'stale'
    if (complete && !relays) return 'noRelays'
    if (!complete || counts.awaitingReport || intervals?.sampledRelays !== relays || !activity.total.requests) {
      return 'incomplete'
    }
  }
  const observation = dataQuality()

  function severity() {
    if (stale) return
    if (publicationIssue === 'expired' || regions.some(({ primary }) => !primary.confirmed && !primary.missing)) {
      return 'error'
    }
    if (incidents.length || (publicationIssue && publicationIssue !== 'publishing')
      || counts.heartbeatOverdue || counts.connectionPressure || counts.highEgress
      || counts.recentRefusals || counts.policySyncPending) return 'warning'
    if (!observation) return 'success'
  }
  return { status: severity(), observation, api, incidents, regions, publicationIssue, missingCounters } as const
}

export type CurrentHealth = ReturnType<typeof currentHealth>
