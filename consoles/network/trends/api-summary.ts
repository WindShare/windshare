import { apiTraffic, clientServices, observedSources, type ApiSource } from './api-traffic.ts'
import type { ApiCounts, ApiOperation, ApiReport, Service } from './model'
import type { Point } from './series'

type Sample = { peak: Point; counts: ApiCounts }
export type ApiIssue =
  | { source: ApiSource; counter: 'server_errors' | 'rate_limited' }
  | { source: 'client'; counter: 'server_errors'; service: Exclude<Service, 'nodes'>; operation: ApiOperation }
  | { source: 'nodes'; counter: 'server_errors'; operation: ApiOperation }

function busiest(previous: Sample | undefined, sample: Sample, field: ApiIssue['counter']) {
  const value = sample.counts[field]
  if (!value) return previous
  if (!previous) return sample
  const difference = value - previous.counts[field] || sample.peak.start - previous.peak.start
  return difference > 0 ? sample : previous
}

// Only attribute an entire range or selected period to one service
// when it accounts for every occurrence of this particular outcome.
export function clientOrigin(reports: ApiReport[], counter: ApiIssue['counter']) {
  const affected = new Set(reports.flatMap(clientServices).filter(row => row[counter]).map(row => row.service))
  return affected.size === 1 ? [...affected][0] : undefined
}

export function apiSummary(points: Point[]) {
  const periods = points.flatMap(peak => peak.api ? [{ peak, report: peak.api, traffic: apiTraffic([peak.api]) }] : [])
  if (!periods.length) return
  const reports = periods.map(period => period.report)
  const totals = apiTraffic(reports)
  const errors: (Sample & { source: ApiSource })[] = []
  const limits: Partial<Record<ApiSource, Sample>> = {}
  for (const source of observedSources(totals)) {
    let error: Sample | undefined
    for (const { peak, traffic } of periods) {
      const sample = { peak, counts: traffic[source] }
      error = busiest(error, sample, 'server_errors')
      limits[source] = busiest(limits[source], sample, 'rate_limited')
    }
    if (error) errors.push({ source, ...error })
  }
  return { totals, errors, limits, clientErrorOrigin: clientOrigin(reports, 'server_errors') }
}

export type ApiSummary = NonNullable<ReturnType<typeof apiSummary>>
