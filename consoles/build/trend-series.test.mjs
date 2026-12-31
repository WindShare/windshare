import assert from 'node:assert/strict'
import test from 'node:test'
import { dailyUsageAt } from '../network/accounting-day.ts'
import { historySeries, liveSeries, summarize } from '../network/trends/series.ts'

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
    complete_minutes: 60, elapsed_minutes: 60, peak_active_sessions: 6, peak_resident_shares: 4, full_pool_samples: 2,
    traffic: { peak_egress_bps: 50, average_egress_bps: 21, high_load_seconds: 30, admission_refusals: 3, egress_bytes: '9007199254740993' },
  }
  const report = {
    periods: [{ start: day, relay, api }, { start: day * 2, relay: null, api: null }, { start: day * 3, relay, api }],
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
