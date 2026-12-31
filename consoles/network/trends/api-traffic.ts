import type { Activity, ApiCounts, ApiPeriod, RequestCounts, Service } from './model'

const apiSources = ['client', 'nodes', 'unclassified'] as const
export type ApiSource = typeof apiSources[number]

// Background ticket refreshes count as client calls, so this cannot measure active users.
const sourceByService = {
  registration: 'client', login: 'client', tickets: 'client', accounts: 'client', devices: 'client',
  nodes: 'nodes',
} as const satisfies Record<Service, Exclude<ApiSource, 'unclassified'>>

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

// Only named rows establish attribution. A single UTC period may contain
// both legacy totals and new rows, so subtracting nodes would inflate client traffic.
export function apiTraffic(input: Activity | readonly ApiPeriod[]): ApiTraffic {
  const live = 'total' in input
  const reports = live ? [input] : input
  const traffic = { client: empty(live), nodes: empty(live), unclassified: empty(false) }
  for (const report of reports) {
    for (const row of report.services) add(traffic[sourceByService[row.service]], row)
    if ('unclassified' in report && report.unclassified) add(traffic.unclassified, report.unclassified)
  }
  return traffic
}

export function clientServices(report: Activity | ApiPeriod) {
  return report.services.filter(row => sourceByService[row.service] === 'client' && row.requests > 0)
}

export function observedSources(traffic: ApiTraffic) {
  // Unattributed traffic makes an empty group unknown, not a measured zero.
  return apiSources.filter(source => traffic[source].requests > 0 ||
    (source !== 'unclassified' && !traffic.unclassified.requests))
}

// Only handler failures and 5xx responses are service incidents. A 429
// can be an expected business restriction such as a nickname cooldown.
export function failedSources(traffic: ApiTraffic) {
  return apiSources.filter(source => traffic[source].server_errors > 0)
}

export function serverErrorRatio({ server_errors, requests }: ApiCounts) {
  return requests ? server_errors / requests : undefined
}
