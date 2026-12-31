import assert from 'node:assert/strict'
import test from 'node:test'
import { dailyUsageAt } from '../network/accounting-day.ts'
import { historyHighlights } from '../network/trends/highlights.ts'
import { historyPoint, historySeries, liveSeries, selectedIndex, summarize } from '../network/trends/series.ts'
import { rank } from '../network/trends/ranking.ts'

const minute = {
  first_second: 1, last_second: 60, requests: 1, server_errors: 0, rate_limited: 0, accounts_created: 0,
  relay: { reporting_relays: 2, active_sessions: 4, resident_shares: 8, intervals: null },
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
  const api = { requests: 5, server_errors: 1, rate_limited: 2, accounts_created: 1 }
  const relay = {
    peak_active_sessions: 6, peak_resident_shares: 4, full_pool_samples: 2,
    traffic: { peak_egress_bps: 50, average_egress_bps: 21, high_load_seconds: 30, admission_refusals: 3, egress_bytes: '9007199254740993' },
  }
  const fullDay = { state: 'complete', minutes: 1440 }
  const report = {
    periods: [{ start: day, relay, api, coverage: fullDay }, { start: day * 2, relay: null, api: null, coverage: { state: 'none' } },
      { start: day * 3, relay, api, coverage: fullDay }],
    daily_relay_usage: [{ day: 3, bytes: '13', accounts: 4 }, { day: 1, bytes: '0', accounts: 0 }],
  }
  const series = historySeries(report, 'days', 'fleet')
  assert.deepEqual(series.points.map(point => point.values.active), [0, undefined, 4])
  assert.equal(series.points[1].values.errors, undefined)
  const { values, coverage, apiSamples } = summarize(series)
  assert.equal(apiSamples, 2)
  assert.equal(coverage, 'partial')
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
  const complete = { start: 0, coverage: { state: 'complete', minutes: 60 }, api: { requests: 8 }, relay: { peak_active_sessions: 1 } }
  const open = { start: 3600, coverage: { state: 'collecting', minutes: 0 }, api: null, relay: null }
  const summary = current => summarize(historySeries({ periods: [complete, current] }, 'hours', 'fleet'))
  assert.equal(summary(open).coverage, 'collecting')
  assert.equal(summary(open).apiPeriods, 1)
  assert.equal(summarize(historySeries({ periods: [open] }, 'hours', 'fleet')).coverage, 'none')
  const sample = { ...open, relay: { peak_active_sessions: 7 } }
  assert.equal(summary(sample).values.sessions, 7)
  assert.equal(summary({ ...sample, coverage: { state: 'partial', complete: 0, elapsed: 1 } }).coverage, 'partial')
  assert.equal(summary({ ...open, coverage: { state: 'none' } }).coverage, 'partial')
})

test('rank uses capacity at the winning peak, exact bytes and missing-last ordering', () => {
  const point = (burst, rate, bytes) => historyPoint({
    coverage: { state: 'collecting', minutes: 10 },
    relay: { peak_5s: { bps: burst, capacity_mbps: 1 },
      traffic: { peak_egress_bps: rate, peak_capacity_mbps: 2, egress_bytes: bytes } },
  }, 'node')
  const first = point(900000, 500000, '9007199254740992')
  const second = point(0, 1000000, '9007199254740993')
  const idle = point(0, 0, '0')
  const missing = historyPoint({ coverage: { state: 'none' }, relay: null }, 'node')
  const order = (column, direction) => [missing, idle, second, first].sort((a, b) => rank(a, b, { column, direction }))
  assert.deepEqual(order('utilization', 'descending'), [first, second, idle, missing])
  assert.deepEqual(order('volume', 'descending'), [second, first, idle, missing])
  assert.deepEqual(order('volume', 'ascending'), [idle, first, second, missing])
})

test('peaks are independent, skip gaps and prefer the newest equally busy UTC period', () => {
  const points = [
    { start: 0, values: { high: 1500, errors: 3, limited: 0, refusals: 10 } },
    { start: 3600, values: { high: 1500, errors: 3, limited: 0, refusals: 1, pools: 2 } },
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
    start, coverage: { state: 'complete', minutes: 1440 }, api: null,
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
    coverage: { state: 'complete', minutes: 2 },
    relay: { traffic: { egress_bytes: '0', sampled_seconds: 120, admission_refusals: 3, connection_refusals } },
  }, 'fleet')
  assert.equal(point().listener, undefined)
  assert.equal(point(counts).values.refusals, 3)
  assert.equal(point(counts).listener.counts.public, undefined)
  assert.equal(point(counts).listener.partial, false)
  assert.equal(point({ ...counts, sampled_seconds: 60 }).listener.partial, true)
  const partial = point({ ...counts, attempt_rate: { count: 0, sampled_seconds: 60 } })
  assert.equal(partial.listener.counts.attempt_rate, 0)
  assert.equal(partial.listener.partial, true)
})
