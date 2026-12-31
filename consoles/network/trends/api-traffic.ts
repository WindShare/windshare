import type { ApiCounts, ApiReport, RequestCounts, Service } from './model'

export const apiSources = ['client', 'nodes'] as const
export type ApiSource = typeof apiSources[number]

// Background ticket refreshes count as client calls, so this cannot measure active users.
const sourceByService = {
  registration: 'client', login: 'client', tickets: 'client', accounts: 'client', devices: 'client',
  nodes: 'nodes',
} as const satisfies Record<Service, ApiSource>

export type TrafficCounts = RequestCounts | ApiCounts

function empty(live: boolean): TrafficCounts {
  const counters = { requests: 0, server_errors: 0, rate_limited: 0 }
  return live ? { ...counters, challenges: 0, other_4xx: 0 } : counters
}

function add(sum: TrafficCounts, row: TrafficCounts) {
  sum.requests += row.requests
  sum.server_errors += row.server_errors
  sum.rate_limited += row.rate_limited
  if ('challenges' in sum && 'challenges' in row) {
    sum.challenges += row.challenges
    sum.other_4xx += row.other_4xx
  }
}

export type ApiTraffic = Record<ApiSource, TrafficCounts>

export function apiTraffic(reports: readonly ApiReport[]): ApiTraffic {
  const live = reports.every(report => 'total' in report || 'challenges' in report)
  const traffic = { client: empty(live), nodes: empty(live) }
  for (const report of reports) {
    for (const row of report.services) add(traffic[sourceByService[row.service]], row)
  }
  return traffic
}

export function clientServices(report: ApiReport) {
  return report.services.filter(row => sourceByService[row.service] === 'client' && row.requests > 0)
}

export function serverErrorRatio({ server_errors, requests }: ApiCounts) {
  return requests ? server_errors / requests : undefined
}
