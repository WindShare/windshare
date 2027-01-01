import assert from 'node:assert/strict'
import test from 'node:test'
import { dailyUsageAt } from '../network/accounting-day.ts'
import { historyHighlights } from '../network/trends/highlights.ts'
import { comparisonRefresh } from '../network/trends/comparison/refresh.ts'
import { incidentCoverage, partialGroup, partialMetric, previewSamples, samplesFor, trendCoverage } from '../network/trends/sampling.ts'
import { historyPoint, historySeries, liveSeries, selectedIndex, summarize } from '../network/trends/series.ts'
import { primaryIncident } from '../network/trends/incidents.ts'
import { hasIncident, rank } from '../network/trends/comparison/ranking.ts'

const minute = {
  first_second: 1, last_second: 60, requests: 1, server_errors: 0, rate_limited: 0, accounts_created: 0,
  services: [{ service: 'nodes', requests: 1, server_errors: 0, rate_limited: 0, challenges: 0, other_4xx: 0 }],
  relay: { reporting_relays: 2, active_sessions: 4, resident_shares: 8, intervals: null },
}

function collection(expected, missing = 0) {
  return { expected, collected: expected - missing }
}

test('a sparse period settles on the first later closed sample', () => {
  const gap = { start: 0, observation: collection(60, 1) }
  const empty = { start: 3600, observation: collection(60, 60) }
  const next = { start: 7200, observation: collection(1) }
  const current = comparisonRefresh([gap], gap)
  const pending = comparisonRefresh([gap, empty], gap)
  const closed = comparisonRefresh([gap, empty, next], gap)
  assert.equal(current.poll, true)
  assert.equal(pending.poll, false)
  assert.equal(closed.poll, false)
  assert.notEqual(current.key, pending.key)
  assert.notEqual(pending.key, closed.key)
  assert.deepEqual(comparisonRefresh([gap, empty, { ...next, observation: collection(2) }], gap), closed)
  assert.deepEqual(comparisonRefresh([gap, empty, { ...next, observation: collection(0) }], gap), pending)
  assert.notEqual(comparisonRefresh([gap, empty, next], empty).key, closed.key)
})

function apiTotals(requests, server_errors = 0, rate_limited = 0) {
  const counts = { requests, server_errors, rate_limited }
  return { ...counts, accounts_created: 0, services: [{ service: 'login', ...counts }] }
}

function fleetCoverage(expected, heartbeats = expected, sampled = heartbeats, affected = 0) {
  return { scope: 'fleet', observed_minutes: expected, heartbeat_minutes: heartbeats, sampled_minutes: sampled,
    timed_out_nodes: affected, max_node_timeout_seconds: affected }
}

function nodeCoverage(expected, heartbeats = expected, sampled = heartbeats) {
  return { scope: 'node', alias: 'west', observed_minutes: expected, heartbeat_minutes: heartbeats,
    sampled_minutes: sampled, timeout_seconds: expected ? 0 : null }
}

test('the overview uses the sampled UTC date even with missing or out-of-order daily usage', () => {
  const day = 86400
  const yesterday = { day: 1, bytes: '300', accounts: 2 }
  const today = { day: 2, bytes: '0', accounts: 0 }
  const days = [yesterday, today]
  assert.deepEqual(dailyUsageAt(days, 2 * day - 1), { day: 1, usage: yesterday })
  assert.deepEqual(dailyUsageAt(days, 2 * day), { day: 2, usage: today })
  assert.equal(dailyUsageAt([yesterday], 2 * day).usage, undefined)
  assert.equal(dailyUsageAt(null, 2 * day).usage, undefined)
})

test('startup, missing rates and idle relays have distinct observation semantics', () => {
  const firstSeries = liveSeries({ minutes: [null, minute] }, 2)
  const first = summarize(firstSeries)
  assert.equal(first.observed, 1)
  assert.equal(trendCoverage(firstSeries, 'bandwidth'), 'partial')
  assert.equal(first.values.shares, 8)
  assert.equal(first.values.egress, undefined)
  assert.equal(first.values.refusals, undefined)
  assert.equal(first.values.errors, 0)

  const intervals = { sampled_relays: 2, egress_bps: 0, admission_refusals: 0 }
  const idle = { ...minute, relay: { ...minute.relay, intervals } }
  assert.equal(trendCoverage(liveSeries({ minutes: [null, idle] }, 2), 'bandwidth'), 'partial')
  const activity = { minutes: [idle, null] }
  const complete = summarize(liveSeries(activity, 2))
  assert.equal(trendCoverage(liveSeries(activity, 2), 'bandwidth'), 'complete')
  assert.equal(complete.values.egress, 0)
  assert.equal(complete.values.refusals, 0)
  assert.equal(complete.values.volume, undefined)
  assert.equal(trendCoverage(liveSeries(activity, 3), 'bandwidth'), 'partial')
  assert.equal(trendCoverage(liveSeries(activity, null), 'bandwidth'), 'unknown')
  assert.equal(trendCoverage(liveSeries({ minutes: [idle] }, 2), 'bandwidth'), 'collecting')
})

test('a missing interval affects traffic, not live gauges or account growth', () => {
  const live = liveSeries({ minutes: [minute, null] }, 2)
  assert.equal(trendCoverage(live, 'bandwidth'), 'partial')
  assert.equal(trendCoverage(live, 'load'), 'complete')
  assert.equal(trendCoverage(live, 'growth'), 'complete')
  const missingRelay = liveSeries({ minutes: [minute, null] }, 3)
  assert.equal(trendCoverage(missingRelay, 'load'), 'partial')
  assert.equal(trendCoverage(missingRelay, 'growth'), 'complete')
  const history = historySeries({ periods: [{
    start: 0, coverage: fleetCoverage(60, 60, 59), observation: collection(60), api: apiTotals(4),
    relay: { peak_active_sessions: 1 },
  }] }, 'hours', 'fleet')
  assert.equal(trendCoverage(history, 'growth'), 'complete')
  assert.equal(trendCoverage(history, 'load'), 'partial')
  assert.equal(partialMetric(history.points[0], 'sessions'), false)
  assert.equal(partialMetric(history.points[0], 'egress'), true)
})

test('relay previews preserve closed slots and exclude the open minute from the scale', () => {
  const report = (count, sampled, bps) => ({
    ...minute, relay: { reporting_relays: count, active_sessions: bps, resident_shares: bps,
      intervals: { sampled_relays: sampled, egress_bps: bps, admission_refusals: 0 } },
  })
  const idle = report(2, 2, 0)
  const partial = report(2, 1, 10)
  const open = report(1, 1, 99)
  const series = liveSeries({ minutes: [idle, null, minute, partial, open] }, 2)
  assert.deepEqual(previewSamples(series, 'egress'), {
    kind: 'sampled', metric: 'egress', peak: 10, samples: [{ value: 0, partial: false }, null, null, { value: 10, partial: true }],
  })
  const shares = previewSamples(series, 'shares')
  assert.deepEqual(shares.samples[2], { value: 8, partial: false })
  assert.deepEqual(shares.samples[3], { value: 10, partial: false })
  assert.equal(previewSamples(series, 'sessions').peak, 10)
  assert.equal(previewSamples(series, 'requests').samples.length, 5)
  const rolled = liveSeries({ minutes: [open, null] }, 2)
  assert.deepEqual(previewSamples(rolled, 'shares').samples, [{ value: 99, partial: true }])
  const starting = liveSeries({ minutes: [null, minute] }, 2)
  assert.equal(previewSamples(starting, 'egress').kind, 'empty')
  assert.equal(previewSamples(starting, 'sessions').kind, 'collecting')
})

test('only closed minutes can leave a relay coverage gap', () => {
  const intervals = { sampled_relays: 2, egress_bps: 0, admission_refusals: 0 }
  const full = { ...minute, first_second: 0, last_second: 59, relay: { ...minute.relay, intervals } }
  const api = { ...apiTotals(1, 1), first_second: 60, last_second: 119 }
  const live = (...minutes) => liveSeries({ minutes }, 2)
  const one = { ...minute.relay, reporting_relays: 1, intervals: { ...intervals, sampled_relays: 1 } }
  for (const [current, afterClose] of [
    [api, 'partial'],
    [{ ...api, relay: one }, 'partial'],
    [{ ...api, relay: minute.relay }, 'partial'],
    [{ ...api, relay: full.relay }, 'complete'],
  ]) {
    const series = live(full, current)
    const summary = summarize(series)
    assert.equal(trendCoverage(series, 'bandwidth'), 'complete')
    assert.equal(summary.values.errors, 1)
    assert.equal(partialGroup(series.points[1], 'load'), false)
    assert.deepEqual(samplesFor(series.points, 'shares'), { samples: 1, expected: 1 })
    const next = live(full, current, null)
    assert.equal(trendCoverage(next, 'bandwidth'), afterClose)
  }
  assert.deepEqual(samplesFor(live(full, api, null).points, 'shares'), { samples: 1, expected: 2 })
  assert.equal(trendCoverage(live(api, null), 'bandwidth'), 'none')
})

test('UTC days join sparse usage by date and preserve exact counters without adding daily users or averaging averages', () => {
  const day = 86400
  const api = { ...apiTotals(5, 1, 2), accounts_created: 1 }
  const relay = {
    peak_active_sessions: 6, peak_resident_shares: 4, full_pool_samples: 2,
    traffic: { peak_egress_bps: 50, average_egress_bps: 21, high_load_seconds: 30, admission_refusals: 3, egress_bytes: '9007199254740993' },
  }
  const fullDay = fleetCoverage(1440)
  const report = {
    periods: [{ start: day, relay, api, observation: collection(1440), coverage: fullDay },
      { start: day * 2, relay: null, api: null, observation: collection(1440, 1440),
        coverage: null },
      { start: day * 3, relay, api, observation: collection(1440), coverage: fullDay }],
    daily_relay_usage: [{ day: 3, bytes: '13', accounts: 4 }, { day: 1, bytes: '0', accounts: 0 }],
  }
  const series = historySeries(report, 'days', 'fleet')
  assert.deepEqual(series.points.map(point => point.values.active), [0, undefined, 4])
  assert.equal(series.points[1].values.errors, undefined)
  const { values, observation } = summarize(series)
  assert.deepEqual(observation, collection(4320, 1440))
  assert.equal(trendCoverage(series, 'bandwidth'), 'partial')
  assert.deepEqual(values, {
    requests: 10, errors: 2, limited: 4, created: 2, refusals: 6, pools: 4, high: 60,
    sessions: 6, shares: 4, egress: 50, volume: 18014398509481986n, recorded: 13n,
  })
  const node = summarize(historySeries(report, 'days', 'node'))
  assert.equal(node.values.recorded, undefined)
  assert.equal(node.values.requests, undefined)
  assert.equal(summarize(historySeries(report, 'hours', 'fleet')).values.recorded, undefined)
})

test('an open UTC boundary contributes values without creating a missing observation', () => {
  const complete = { start: 0, coverage: fleetCoverage(60), observation: collection(60), api: apiTotals(8), relay: { peak_active_sessions: 1 } }
  const open = { start: 3600, coverage: fleetCoverage(0), observation: collection(0), api: null, relay: null }
  const series = (...periods) => historySeries({ periods }, 'hours', 'fleet')
  assert.equal(trendCoverage(series(complete, open), 'bandwidth'), 'collecting')
  assert.deepEqual(summarize(series(complete, open)).observation, collection(60))
  assert.equal(trendCoverage(series(open), 'bandwidth'), 'none')
  const sample = { ...open, relay: { peak_active_sessions: 7 } }
  assert.equal(summarize(series(complete, sample)).values.sessions, 7)
  assert.equal(trendCoverage(series(complete, { ...sample, coverage: fleetCoverage(1, 1, 0) }), 'bandwidth'), 'partial')
  assert.equal(trendCoverage(series(complete, { ...open, coverage: fleetCoverage(1, 0) }), 'bandwidth'), 'partial')
  assert.equal(historyPoint(complete, 'fleet').values.timedOutNodes, 0)
})

test('unobserved minutes and missed heartbeats do not assert a timeout', () => {
  const period = { start: 0, api: apiTotals(3), observation: collection(60, 4),
    coverage: fleetCoverage(56, 56, 56, null), relay: { peak_active_sessions: 0 } }
  const series = historySeries({ periods: [period] }, 'hours', 'fleet')
  const [point] = series.points
  for (const group of ['growth', 'service', 'load']) assert.equal(partialGroup(point, group), true)
  assert.equal(point.values.timedOutNodes, undefined)
  assert.deepEqual(summarize(series).observation, collection(60, 4))
  const observed = historyPoint({ ...period, coverage: { ...nodeCoverage(56, 54), timeout_seconds: null } }, 'node')
  assert.equal(observed.values.timeoutSeconds, undefined)
  const confirmed = historyPoint({ ...period, coverage: { ...nodeCoverage(56, 54), timeout_seconds: 18 } }, 'node')
  assert.equal(confirmed.values.timeoutSeconds, 18)
  assert.equal(observed.observation.collected, 56)
  assert.equal(observed.api, undefined)
  assert.equal(historyPoint({ ...period, coverage: null }, 'node').values.timeoutSeconds, undefined)
})

test('hourly incidents retain overnight peaks across the UTC daily reset', () => {
  const hour = 3600
  const midnight = 24 * hour
  const period = (start, errors) => ({
    start, observation: collection(60), relay: null, coverage: null,
    api: apiTotals(120, errors),
  })
  const yesterday = period(midnight - 5 * hour, 12)
  const today = period(midnight, 0)
  const hours = historySeries({ periods: [yesterday, today] }, 'hours', 'fleet')
  assert.deepEqual(historyHighlights(historySeries({ periods: [today] }, 'days', 'fleet')), [])
  const [incident] = historyHighlights(hours)
  assert.equal(incident.peak.start, yesterday.start)
  assert.equal(incident.peak.api.server_errors, 12)
  assert.equal(incident.group, 'service')
  assert.equal(incident.sort, undefined)
})

test('quiet hours require verified collection and measured relay counters, including pool samples', () => {
  const api = apiTotals(120)
  const listener = { sampled_seconds: 3600, senders: 0, receivers: 0, controls: 0 }
  const traffic = { high_load_seconds: 0, admission_refusals: 0, egress_bytes: '0', sampled_seconds: 3600, connection_refusals: listener }
  const relay = { peak_active_sessions: 0, full_pool_samples: 0, traffic }
  const quiet = { start: 0, observation: collection(60), coverage: fleetCoverage(60), relay, api }
  const open = { start: 3600, observation: collection(0), coverage: fleetCoverage(0), relay: null, api: null }
  const inspect = (...periods) => incidentCoverage(historySeries({ periods }, 'hours', 'fleet').points)
  const check = (...periods) => inspect(...periods).status
  assert.equal(check(open), 'empty')
  assert.equal(check({ ...open, api }), 'collecting')
  assert.equal(check(quiet, open), 'complete')
  assert.equal(check(quiet, { ...open, coverage: fleetCoverage(0, 0, 0, null) }), 'complete')
  assert.equal(check({ ...quiet, coverage: fleetCoverage(60, 60, 60, null) }), 'partial')
  const lost = { ...open, observation: collection(60, 60) }
  assert.equal(check(lost), 'empty')
  assert.equal(check(quiet, lost), 'partial')
  const report = historySeries({ periods: [quiet], reported_batch_drops: 2 }, 'hours', 'fleet')
  assert.equal(incidentCoverage(report.points).status, 'complete')
  assert.equal(partialGroup(report.points[0], 'service'), false)
  assert.deepEqual(summarize(report).observation, collection(60))
  assert.equal(check({ ...quiet, observation: collection(60, 1) }), 'partial')
  assert.equal(check({ ...quiet, coverage: fleetCoverage(60, 60, 59) }), 'partial')
  assert.equal(check({ ...quiet, relay: { ...relay, full_pool_samples: null } }), 'partial')
  for (const connection_refusals of [undefined, { ...listener, sampled_seconds: 60 }]) {
    const partial = { ...quiet, relay: { ...relay, traffic: { ...traffic, connection_refusals } } }
    assert.equal(check(partial), 'partial')
    assert.deepEqual([...inspect(partial).gaps], ['listener'])
    const series = historySeries({ periods: [partial] }, 'hours', 'fleet')
    assert.equal(trendCoverage(series, 'service'), 'partial')
    assert.equal(trendCoverage(series, 'bandwidth'), 'complete')
    assert.equal(trendCoverage(series, 'load'), 'complete')
  }
  assert.equal(check({ ...quiet, relay: null, api: null, coverage: fleetCoverage(60, 0, 0, 1) }), 'partial')
})

test('live relay trends follow closed minutes while incidents and peaks include the open minute', () => {
  const sample = (start, count) => ({
    ...minute, first_second: start, last_second: start + 59,
    relay: { reporting_relays: count, active_sessions: count * 5, resident_shares: count * 4,
      intervals: { sampled_relays: count, egress_bps: count * 10_000_000, admission_refusals: 0 } },
  })
  const open = { ...sample(120, 1), last_second: 123, ...apiTotals(1, 1) }
  open.relay.intervals.admission_refusals = 1
  const series = liveSeries({ minutes: [sample(60, 20), open] }, 20)
  assert.equal(series.points[selectedIndex(series, 'bandwidth')].values.egress, 200_000_000)
  assert.equal(selectedIndex(series, 'load'), 0)
  assert.equal(selectedIndex(series, 'service'), 1)
  assert.equal(selectedIndex(series, 'growth'), 1)
  assert.equal(selectedIndex(series, 'bandwidth', 120), 1)
  const summary = summarize(series)
  assert.equal(trendCoverage(series, 'bandwidth'), 'complete')
  assert.equal(partialGroup(series.points[1], 'bandwidth'), false)
  assert.equal(summary.api.errors[0].peak.start, 120)
  assert.equal(summary.values.refusals, 1)

  const next = liveSeries({ minutes: [sample(120, 18), sample(180, 19), sample(240, 20)] }, 20)
  assert.equal(selectedIndex(next, 'load', 120), 0)
  assert.equal(selectedIndex(next, 'load', 60), 1)
  assert.equal(selectedIndex(next, 'bandwidth'), 1)
  assert.equal(partialGroup(next.points[1], 'bandwidth'), true)
  assert.equal(summarize(next).values.egress, 200_000_000)
})

test('live defaults distinguish idle relays, missing intervals, API-only minutes and startup', () => {
  const idle = { ...minute, first_second: 0, last_second: 59,
    relay: { ...minute.relay, intervals: { sampled_relays: 2, egress_bps: 0, admission_refusals: 0 } } }
  const heartbeat = { ...minute, first_second: 60, last_second: 119 }
  const api = { ...minute, first_second: 120, last_second: 179, relay: undefined }
  const live = (...minutes) => liveSeries({ minutes }, 2)
  const series = live(idle, heartbeat, api, null)
  assert.equal(selectedIndex(series, 'bandwidth'), 0)
  assert.equal(selectedIndex(series, 'load'), 1)
  assert.equal(selectedIndex(series, 'service'), 2)
  assert.equal(selectedIndex(live(null, idle), 'bandwidth'), 1)
  assert.equal(selectedIndex(live(idle, null), 'bandwidth'), 0)
  assert.equal(selectedIndex(live(null), 'load'), -1)
})

test('node ranking sorts measured timeouts ahead of partial samples and keeps unknowns last', () => {
  const period = (start, coverage) => ({ start, coverage, api: null, relay: null })
  const fleet = historySeries({ periods: [
    period(0, fleetCoverage(60, 60, 0)),
    period(3600, fleetCoverage(60, 0, 0, 2)),
    period(7200, fleetCoverage(60, 30, 20, 1)),
  ] }, 'hours', 'fleet')
  const [highlight] = historyHighlights(fleet)
  assert.equal(highlight.peak.start, 3600)
  const relays = [null, nodeCoverage(60, 60, 0), { ...nodeCoverage(60, 0), timeout_seconds: 3420 },
    { ...nodeCoverage(20, 4), timeout_seconds: 578 }]
    .map(coverage => historyPoint(period(3600, coverage), 'node'))
  relays.sort((a, b) => rank(a, b, highlight.sort))
  assert.deepEqual(relays.map(point => point.values.timeoutSeconds), [3420, 578, 0, undefined])
  assert.equal(historyHighlights({ ...fleet, points: fleet.points.slice(0, 1) }).length, 0)
})

test('fleet timeouts rank affected nodes then worst node duration then recency', () => {
  const period = (start, nodes, seconds = 0) => ({
    start, coverage: { ...fleetCoverage(60, 57, 0, nodes), max_node_timeout_seconds: seconds },
  })
  const errors = { start: 0, api: apiTotals(3, 3) }
  const issues = (...periods) => historyHighlights(historySeries({ periods: [errors, ...periods] }, 'hours', 'fleet'))
  assert.deepEqual(issues(period(3600, 0)).map(item => item.metric), ['errors'])
  const peaks = issues(period(3600, 2), period(7200, 2), period(10800, 1))
  assert.deepEqual(peaks.map(item => item.metric), ['errors', 'timeout'])
  assert.equal(peaks[1].peak.start, 7200)
  assert.equal(issues(period(3600, 1, 3000), period(7200, 1, 5))[1].peak.start, 3600)
  assert.deepEqual(peaks[1].timeout, { scope: 'fleet', affectedNodes: 2 })
  assert.deepEqual(peaks[1].sort, { column: 'timeoutSeconds', direction: 'descending' })
})

test('node timeouts select the period with most overdue seconds', () => {
  const before = { start: 0, coverage: { ...nodeCoverage(1440, 1429), timeout_seconds: 300 } }
  const after = { start: 86400, coverage: { ...nodeCoverage(10, 8), timeout_seconds: 120 } }
  const series = historySeries({ periods: [after, before] }, 'days', 'node')
  const [incident] = historyHighlights(series)
  assert.deepEqual(incident.timeout, { scope: 'node', totalSeconds: 420, peakSeconds: 300 })
  assert.equal(incident.peak.start, 0)
  assert.equal(summarize(series).values.timeoutSeconds, 420)
})

test('rank uses capacity at the winning peak, exact bytes and missing-last ordering', () => {
  const point = (burst, rate, bytes) => historyPoint({
    coverage: nodeCoverage(10),
    relay: { peak_5s: { bps: burst, capacity_mbps: 1 },
      traffic: { peak_egress_bps: rate, peak_capacity_mbps: 2, egress_bytes: bytes } },
  }, 'node')
  const first = point(900000, 500000, '9007199254740992')
  const second = point(0, 1000000, '9007199254740993')
  const idle = point(0, 0, '0')
  const missing = historyPoint({ coverage: null, relay: null }, 'node')
  const order = (column, direction) => [missing, idle, second, first].sort((a, b) => rank(a, b, { column, direction }))
  assert.deepEqual(order('utilization', 'descending'), [first, second, idle, missing])
  assert.deepEqual(order('volume', 'descending'), [second, first, idle, missing])
  assert.deepEqual(order('volume', 'ascending'), [idle, first, second, missing])
})

test('peaks are independent, skip gaps and prefer the newest equally busy UTC period', () => {
  const points = [
    { start: 0, api: apiTotals(3, 3), values: { high: 1500, errors: 3, limited: 0, refusals: 10 } },
    { start: 3600, api: apiTotals(3, 3), values: { high: 1500, errors: 3, limited: 0, refusals: 1, pools: 2 } },
    { start: 7200, values: { high: 600, pools: 8 } },
    { start: 10800, values: { high: 0 } },
  ]
  const peaks = points => historyHighlights({ range: 'hours', scope: 'fleet', points })
  for (const window of [points, points.toReversed()]) {
    const byKey = Object.fromEntries(peaks(window).map(item => [item.metric, item]))
    assert.equal(byKey.errors.peak.start, 3600)
    assert.equal(byKey.errors.group, 'service')
    assert.equal(byKey.errors.sort, undefined)
    assert.equal(byKey.refusals.peak.start, 0)
    assert.equal(byKey.refusals.sort.column, 'refusals')
    assert.equal(byKey.pools.peak.start, 7200)
    assert.equal(byKey.pools.sort.column, 'pools')
    assert.equal(byKey.limited, undefined)
    assert.equal(byKey.high.peak.start, 3600)
    assert.equal(byKey.high.group, 'load')
    assert.deepEqual(byKey.high.sort, { column: 'high', direction: 'descending' })
  }
  assert.deepEqual(peaks([null, { start: 0, values: {} }, points[3]]), [])
  const start = peaks(points).find(item => item.metric === 'high').peak.start
  const hours = points => ({ range: 'hours', scope: 'fleet', points })
  assert.equal(selectedIndex(hours(points), 'load', start), 1)
  assert.equal(selectedIndex(hours(points.slice(1)), 'load', start), 0)
  assert.equal(selectedIndex(hours(points.slice(2)), 'load', start), 1)
  assert.equal(selectedIndex(hours(points), 'load'), 3)
})

test('high load uses summed node seconds, independent of peak throughput and session count', () => {
  const day = 86_400
  const period = (start, high, peak) => ({
    start, coverage: fleetCoverage(1440), api: null,
    relay: { peak_active_sessions: peak, traffic: { high_load_seconds: high, peak_egress_bps: peak, egress_bytes: '0' } },
  })
  const report = { periods: [period(0, day + 1, 1), period(day, day, 2)] }
  const fleet = historySeries(report, 'days', 'fleet')
  assert.equal(summarize(fleet).values.high, 2 * day + 1)
  const [highlight] = historyHighlights(fleet)
  assert.equal(highlight.peak.start, 0)
  const relays = [undefined, 0, 300, 1200].map(high => historyPoint(period(0, high, 0), 'node'))
  relays.sort((a, b) => rank(a, b, highlight.sort))
  assert.deepEqual(relays.map(point => point.values.high), [1200, 300, 0, undefined])
  const [node] = historyHighlights({ scope: 'node', range: 'days', points: relays })
  assert.equal(node.group, 'load')
  assert.equal(node.sort, undefined)
  assert.deepEqual(historyHighlights(liveSeries({ minutes: [{ ...minute, server_errors: 1 }] }, 2)), [])
})

test('optional listener categories keep unknown, partial and measured zero separate from admissions', () => {
  const counts = { senders: 8, receivers: 0, controls: 0, sampled_seconds: 120 }
  const point = connection_refusals => historyPoint({
    coverage: fleetCoverage(2),
    relay: { traffic: { egress_bytes: '0', sampled_seconds: 120, admission_refusals: 3, connection_refusals } },
  }, 'fleet')
  assert.equal(point().listener, undefined)
  assert.equal(point(counts).values.refusals, 3)
  assert.equal(point(counts).listener.all.some(row => row.kind === 'public'), false)
  assert.equal(point(counts).listener.partial, false)
  assert.equal(point({ ...counts, sampled_seconds: 60 }).listener.partial, true)
  const partial = point({ ...counts, attempt_rate: { count: 0, sampled_seconds: 60 } })
  assert.equal(partial.listener.all.find(row => row.kind === 'attempt_rate').count, 0)
  assert.equal(partial.listener.partial, true)
})

test('listener-only incidents select and rank the right period without increasing admissions', () => {
  function period(start, controls, admissions = 0) {
    const connection_refusals = controls === undefined ? undefined : {
      sampled_seconds: 60, senders: 0, receivers: 0, controls,
    }
    return { start, relay: { traffic: { egress_bytes: '0', admission_refusals: admissions, sampled_seconds: 60, connection_refusals } } }
  }
  const periods = [period(0, 0), period(3600, 3), period(7200, 1)]
  const series = historySeries({ periods }, 'hours', 'fleet')
  const highlights = historyHighlights(series)
  assert.equal(highlights.length, 1)
  const [peak] = highlights
  assert.equal(peak.peak.start, 3600)
  assert.equal(peak.group, 'service')
  assert.equal(peak.metric, 'connectionRefusals')
  assert.equal(peak.reason, 'controls')
  assert.equal(primaryIncident(peak.peak.values), peak.metric)
  assert.equal(primaryIncident(summarize(series).values), peak.metric)
  assert.equal(hasIncident('connectionRefusals', peak.peak), true)
  assert.equal(hasIncident('refusals', peak.peak), false)
  assert.deepEqual(peak.sort, { column: peak.metric, direction: 'descending' })
  const nodes = [undefined, 0, 1, 2].map(count => historyPoint(period(3600, count), 'node'))
  nodes.sort((a, b) => rank(a, b, peak.sort))
  assert.deepEqual(nodes.map(node => node.values.connectionRefusals), [2, 1, 0, undefined])
  for (const scope of ['node', 'fleet']) {
    const days = historySeries({ periods: [...periods, period(10800, 3, 3)] }, 'days', scope)
    const { values } = summarize(days)
    assert.equal(values.refusals, 3)
    assert.equal(values.connectionRefusals, 7)
    assert.deepEqual(historyHighlights(days).map(item => item.metric), ['refusals', 'connectionRefusals'])
    assert.equal(historyHighlights(days)[1].peak.start, 10800)
  }
  const mixed = period(10800, 0)
  mixed.relay.traffic.connection_refusals.public = { count: 2, sampled_seconds: 60 }
  const all = historySeries({ periods: [...periods, mixed] }, 'hours', 'fleet')
  assert.equal(historyHighlights(all)[0].reason, undefined)
  assert.equal(summarize(all).values.connectionRefusals, 6)
})
