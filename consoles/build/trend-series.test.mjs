import assert from 'node:assert/strict'
import test from 'node:test'
import { dailyUsageAt } from '../network/accounting-day.ts'
import { historyHighlights } from '../network/trends/highlights.ts'
import { historyPoint, historySeries, incidentCoverage, liveSeries, partialGroup, selectedIndex, summarize } from '../network/trends/series.ts'
import { primaryIncident } from '../network/trends/incidents.ts'
import { hasIncident, rank } from '../network/trends/ranking.ts'

const minute = {
  first_second: 1, last_second: 60, requests: 1, server_errors: 0, rate_limited: 0, accounts_created: 0,
  services: [{ service: 'nodes', requests: 1, server_errors: 0, rate_limited: 0, challenges: 0, other_4xx: 0 }],
  relay: { reporting_relays: 2, active_sessions: 4, resident_shares: 8, intervals: null },
}

function collection(expected, lost = 0, unknown = 0) {
  return { expected, collected: expected - lost - unknown, lost, unknown }
}

function legacyApi(requests, server_errors = 0, rate_limited = 0) {
  const unclassified = { requests, server_errors, rate_limited }
  return { ...unclassified, accounts_created: 0, services: [], unclassified }
}

function fleetCoverage(expected, heartbeats = expected, sampled = heartbeats, affected = 0, seconds = 0) {
  return { scope: 'fleet', collection: collection(expected), heartbeat_minutes: heartbeats, sampled_minutes: sampled,
    timed_out_nodes: affected, timeout_seconds: expected ? seconds : null }
}

function nodeCoverage(expected, heartbeats = expected, sampled = heartbeats) {
  return { scope: 'node', alias: 'west', collection: collection(expected), heartbeat_minutes: heartbeats,
    sampled_minutes: sampled, timeout_seconds: expected ? 0 : null, longest_timeout: null }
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
  const first = summarize(liveSeries({ minutes: [null, minute] }, 2))
  assert.equal(first.observed, 1)
  assert.equal(first.coverage, 'partial')
  assert.equal(first.values.shares, 8)
  assert.equal(first.values.egress, undefined)
  assert.equal(first.values.refusals, undefined)
  assert.equal(first.values.errors, 0)

  const intervals = { sampled_relays: 2, egress_bps: 0, admission_refusals: 0 }
  const idle = { ...minute, relay: { ...minute.relay, intervals } }
  const activity = { minutes: [null, idle] }
  const complete = summarize(liveSeries(activity, 2))
  assert.equal(complete.coverage, 'complete')
  assert.equal(complete.values.egress, 0)
  assert.equal(complete.values.refusals, 0)
  assert.equal(complete.values.volume, undefined)
  assert.equal(summarize(liveSeries(activity, 3)).coverage, 'partial')
  assert.equal(summarize(liveSeries(activity, null)).coverage, 'unknown')
  assert.equal(summarize(liveSeries({ minutes: [idle, { ...minute, relay: undefined }] }, 2)).coverage, 'partial')
})

test('UTC days join sparse usage by date and preserve exact counters without adding daily users or averaging averages', () => {
  const day = 86400
  const api = { ...legacyApi(5, 1, 2), accounts_created: 1 }
  const relay = {
    peak_active_sessions: 6, peak_resident_shares: 4, full_pool_samples: 2,
    traffic: { peak_egress_bps: 50, average_egress_bps: 21, high_load_seconds: 30, admission_refusals: 3, egress_bytes: '9007199254740993' },
  }
  const fullDay = fleetCoverage(1440)
  const report = {
    periods: [{ start: day, relay, api, api_coverage: collection(1440), coverage: fullDay },
      { start: day * 2, relay: null, api: null, api_coverage: collection(1440, 0, 1440),
        coverage: { ...fleetCoverage(1440, 0), collection: collection(1440, 0, 1440) } },
      { start: day * 3, relay, api, api_coverage: collection(1440), coverage: fullDay }],
    daily_relay_usage: [{ day: 3, bytes: '13', accounts: 4 }, { day: 1, bytes: '0', accounts: 0 }],
  }
  const series = historySeries(report, 'days', 'fleet')
  assert.deepEqual(series.points.map(point => point.values.active), [0, undefined, 4])
  assert.equal(series.points[1].values.errors, undefined)
  const { values, coverage, apiCoverage } = summarize(series)
  assert.deepEqual(apiCoverage, collection(4320, 0, 1440))
  assert.equal(coverage, 'partial')
  assert.deepEqual(values, {
    requests: 10, errors: 2, limited: 4, created: 2, refusals: 6, pools: 4, high: 60,
    sessions: 6, shares: 4, egress: 50, volume: 18014398509481986n, recorded: 13n, timeoutSeconds: 0,
  })
  const node = summarize(historySeries(report, 'days', 'node'))
  assert.equal(node.values.recorded, undefined)
  assert.equal(node.values.requests, undefined)
  assert.equal(summarize(historySeries(report, 'hours', 'fleet')).values.recorded, undefined)
})

test('an open UTC boundary contributes values without creating a missing observation', () => {
  const complete = { start: 0, coverage: fleetCoverage(60), api_coverage: collection(60), api: legacyApi(8), relay: { peak_active_sessions: 1 } }
  const open = { start: 3600, coverage: fleetCoverage(0), api_coverage: collection(0), api: null, relay: null }
  const summary = current => summarize(historySeries({ periods: [complete, current] }, 'hours', 'fleet'))
  assert.equal(summary(open).coverage, 'collecting')
  assert.deepEqual(summary(open).apiCoverage, collection(60))
  assert.equal(summarize(historySeries({ periods: [open] }, 'hours', 'fleet')).coverage, 'none')
  const sample = { ...open, relay: { peak_active_sessions: 7 } }
  assert.equal(summary(sample).values.sessions, 7)
  assert.equal(summary({ ...sample, coverage: fleetCoverage(1, 1, 0) }).coverage, 'partial')
  assert.equal(summary({ ...open, coverage: fleetCoverage(1, 0) }).coverage, 'partial')
  assert.equal(summary({ ...open, coverage: null }).values.timeoutSeconds, 0)
})

test('partial API minutes, collector losses and heartbeat coverage stay independent', () => {
  const period = { start: 0, api: legacyApi(3), api_coverage: collection(60, 1, 3),
    coverage: fleetCoverage(12), relay: { peak_active_sessions: 0 } }
  const series = historySeries({ periods: [period] }, 'hours', 'fleet')
  const [point] = series.points
  assert.equal(partialGroup(point, 'growth'), true)
  assert.equal(partialGroup(point, 'service'), true)
  assert.equal(partialGroup(point, 'load'), false)
  assert.equal(point.values.errors, 0)
  assert.equal(point.values.timeoutSeconds, 0)
  assert.deepEqual(summarize(series).apiCoverage, collection(60, 1, 3))
  assert.deepEqual(historyHighlights(series), [])

  const observed = historyPoint({ ...period, coverage: { ...nodeCoverage(56, 54), collection: collection(60, 1, 3) } }, 'node')
  const unknown = historyPoint({ ...period, coverage: { ...nodeCoverage(0), collection: collection(60, 1, 59) } }, 'node')
  assert.equal(observed.values.timeoutSeconds, 0)
  assert.equal(unknown.values.timeoutSeconds, undefined)
  assert.equal(observed.apiCoverage, undefined)
  assert.equal(rank(unknown, point, { column: 'timeoutSeconds', direction: 'descending' }), 1)
})

test('hourly incidents retain overnight peaks across the UTC daily reset', () => {
  const hour = 3600
  const midnight = 24 * hour
  const period = (start, errors) => ({
    start, api_coverage: collection(60), relay: null, coverage: null,
    api: legacyApi(120, errors),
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
  const api = { requests: 120, server_errors: 0, rate_limited: 0, accounts_created: 0 }
  const listener = { sampled_seconds: 3600, senders: 0, receivers: 0, controls: 0 }
  const traffic = { high_load_seconds: 0, admission_refusals: 0, egress_bytes: '0', sampled_seconds: 3600, connection_refusals: listener }
  const relay = { peak_active_sessions: 0, full_pool_samples: 0, traffic }
  const quiet = { start: 0, api_coverage: collection(60), coverage: fleetCoverage(60), relay, api }
  const open = { start: 3600, api_coverage: collection(0), coverage: fleetCoverage(0), relay: null, api: null }
  const check = (...periods) => incidentCoverage(historySeries({ periods }, 'hours', 'fleet').points)
  assert.equal(check(open), 'empty')
  assert.equal(check({ ...open, api }), 'partial')
  assert.equal(check(quiet, open), 'complete')
  const lost = { ...open, api_coverage: collection(60, 60) }
  assert.equal(check(lost), 'lost')
  assert.equal(check(quiet, lost), 'lost')
  assert.equal(check({ ...quiet, api_coverage: collection(60, 0, 1) }), 'unknown')
  assert.equal(check({ ...quiet, coverage: fleetCoverage(60, 60, 59) }), 'partial')
  assert.equal(check({ ...quiet, relay: { ...relay, full_pool_samples: null } }), 'partial')
  for (const connection_refusals of [undefined, { ...listener, sampled_seconds: 60 }]) {
    assert.equal(check({ ...quiet, relay: { ...relay, traffic: { ...traffic, connection_refusals } } }), 'partial')
  }
  assert.equal(check({ ...quiet, relay: null, api: null, coverage: fleetCoverage(60, 0, 0, 1, 3420) }), 'partial')
})

test('observation gaps keep both UTC edges and use only measured neighbors for comparison', () => {
  const hour = 3600
  const report = (start, lost = 0, unknown = 0) => ({
    start, coverage: { ...fleetCoverage(60), collection: collection(60, lost, unknown) },
  })
  const periods = [report(0), report(hour, 0, 10), report(2 * hour, 0, 10), report(3 * hour, 4)]
  const unknown = { start: 2 * hour - 600, end: 2 * hour + 600 }
  const lost = { start: 4 * hour - 240, end: 4 * hour }
  const input = { periods, longest_gaps: { unknown, lost } }
  const series = historySeries(input, 'hours', 'fleet')
  assert.deepEqual(series.gaps, [
    { kind: 'lost', span: lost, startPeriod: 3 * hour, endPeriod: 3 * hour, before: 2 * hour, after: undefined },
    { kind: 'unknown', span: unknown, startPeriod: hour, endPeriod: 2 * hour, before: 0, after: 3 * hour },
  ])
  assert.deepEqual(historyHighlights(series), [])
  assert.equal(historySeries(input, 'hours', 'node').gaps, undefined)
})

test('a silent daily period stays inspectable without selecting an expired or unobserved comparison', () => {
  const day = 86400
  const silent = { ...fleetCoverage(1440, 0), collection: collection(1440, 0, 1440), timeout_seconds: null }
  const periods = [{ start: 2 * day, coverage: silent }, { start: 3 * day, coverage: null }]
  const unknown = { start: 2 * day, end: 3 * day }
  const lost = { start: 0, end: day }
  const series = historySeries({ periods, longest_gaps: { unknown, lost } }, 'days', 'fleet')
  assert.deepEqual(series.gaps, [
    { kind: 'unknown', span: unknown, startPeriod: 2 * day, endPeriod: 2 * day, before: undefined, after: undefined },
  ])
  assert.equal(summarize(series).values.timeoutSeconds, undefined)
})

test('node ranking sorts measured timeouts ahead of partial samples and keeps unknowns last', () => {
  const period = (start, coverage) => ({ start, coverage, api: null, relay: null })
  const fleet = historySeries({ periods: [
    period(0, fleetCoverage(60, 60, 0)),
    period(3600, fleetCoverage(60, 0, 0, 2, 3420)),
    period(7200, fleetCoverage(60, 30, 20, 1, 125)),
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

test('fleet timeouts rank wall seconds, then distinct nodes, then the latest period', () => {
  const period = (start, seconds, nodes) => ({ start, coverage: fleetCoverage(60, 57, 0, nodes, seconds) })
  const overnight = period(3600, 40, 1)
  const delayed = period(7200, 1, 1)
  const wider = period(10800, 40, 2)
  const brief = period(14400, 1, 4)
  const peak = (...periods) => historyHighlights(historySeries({ periods }, 'hours', 'fleet'))[0]
  assert.equal(peak(overnight, delayed).peak.start, overnight.start)
  assert.equal(peak(brief, overnight).peak.start, overnight.start)
  assert.equal(peak(wider, period(18000, 40, 1)).peak.start, wider.start)
  const winner = peak(wider, period(0, 40, 2), brief)
  assert.equal(winner.peak.start, wider.start)
  assert.deepEqual(winner.timeout, { scope: 'fleet', seconds: 40, affectedNodes: 2 })
  assert.deepEqual(winner.sort, { column: 'timeoutSeconds', direction: 'descending' })
  assert.equal(winner.group, 'load')
})

test('jitter and pre-timing history stay out of incidents and API errors precede real timeouts', () => {
  const errors = { start: 0, api: legacyApi(3, 3) }
  const highlights = (...periods) => historyHighlights(historySeries({ periods: [errors, ...periods] }, 'hours', 'fleet'))
  const jitter = { start: 3600, coverage: fleetCoverage(5, 3) }
  const earlier = { start: 7200, coverage: { ...fleetCoverage(60, 40), timeout_seconds: null } }
  assert.deepEqual(highlights(jitter, earlier).map(item => item.metric), ['errors'])
  assert.equal(historyPoint(earlier, 'fleet').values.timeoutSeconds, undefined)
  const timeout = { start: 10800, coverage: fleetCoverage(60, 56, 56, 2, 61) }
  assert.deepEqual(highlights(jitter, timeout).map(item => item.metric), ['errors', 'timeout'])
})

test('node timeouts pin the start of the longest verified run and retain the full observed total', () => {
  const longest_timeout = { start: 86400 - 120, end: 86400 + 120 }
  const before = { start: 0, coverage: { ...nodeCoverage(1440, 1429), timeout_seconds: 300, longest_timeout: { start: 60, end: 240 } } }
  const after = { start: 86400, coverage: { ...nodeCoverage(10, 8), timeout_seconds: 120, longest_timeout: { start: 86400, end: 86520 } } }
  const unknown = { start: 172800, coverage: { ...nodeCoverage(0), collection: collection(15, 2, 13) } }
  const series = historySeries({ periods: [unknown, after, before], longest_timeout }, 'days', 'node')
  const [gap] = historyHighlights(series)
  assert.deepEqual(gap.timeout, { scope: 'node', seconds: 240, longest: longest_timeout, totalSeconds: 420 })
  assert.equal(gap.peak.start, before.start)
  assert.equal(gap.sort, undefined)
  assert.equal(gap.group, 'load')
  const quiet = { start: 0, coverage: nodeCoverage(60, 60, 0) }
  assert.deepEqual(historyHighlights(historySeries({ periods: [quiet, unknown] }, 'days', 'node')), [])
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
    { start: 0, api: legacyApi(3, 3), values: { high: 1500, errors: 3, limited: 0, refusals: 10 } },
    { start: 3600, api: legacyApi(3, 3), values: { high: 1500, errors: 3, limited: 0, refusals: 1, pools: 2 } },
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
  assert.equal(selectedIndex(points, start), 1)
  assert.equal(selectedIndex(points.slice(1), start), 0)
  assert.equal(selectedIndex(points.slice(2), start), 1)
  assert.equal(selectedIndex(points), 3)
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
