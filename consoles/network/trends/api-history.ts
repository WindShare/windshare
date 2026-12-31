import { apiTraffic, clientServices, observedSources, type ApiSource } from './api-traffic.ts'
import type { ApiCounts, ApiPeriod } from './model'
import type { Point } from './series'

type Sample = { peak: Point; counts: ApiCounts }

function busiest(previous: Sample | undefined, sample: Sample, field: 'server_errors' | 'rate_limited') {
  const value = sample.counts[field]
  if (!value) return previous
  if (!previous) return sample
  const difference = value - previous.counts[field] || sample.peak.start - previous.peak.start
  return difference > 0 ? sample : previous
}

// A single label may describe the whole range only if all failures in
// this source came from that service, including outside the peak period.
function errorOrigin(reports: ApiPeriod[]) {
  const affected = new Set(reports.flatMap(clientServices).filter(row => row.server_errors).map(row => row.service))
  return affected.size === 1 ? [...affected][0] : undefined
}

export function apiHistory(points: Point[]) {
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
  return { totals, errors, limits, clientErrorOrigin: errorOrigin(reports) }
}

export type ApiHistory = NonNullable<ReturnType<typeof apiHistory>>
