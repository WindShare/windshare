import assert from 'node:assert/strict'
import test from 'node:test'
import { apiTraffic, clientServices, observedSources, serverErrorRatio } from '../network/trends/api-traffic.ts'
import { historyHighlights } from '../network/trends/highlights.ts'
import { historySeries, summarize } from '../network/trends/series.ts'

function counts(requests, server_errors = 0, rate_limited = 0) {
  return { requests, server_errors, rate_limited }
}

function live(service, requests, errors = 0, limited = 0, challenges = 0, other_4xx = 0) {
  return { service, ...counts(requests, errors, limited), challenges, other_4xx }
}

test('a failed login stays at 100% alongside fifteen successful node reports', () => {
  const traffic = apiTraffic({
    total: counts(16, 1), services: [live('nodes', 15), live('login', 1, 1)],
  })
  assert.equal(serverErrorRatio(traffic.client), 1)
  assert.equal(serverErrorRatio(traffic.nodes), 0)
  assert.deepEqual(observedSources(traffic), ['client', 'nodes'])
})

test('live client totals preserve challenge, client error and throttle counters for drilldown', () => {
  const report = {
    total: counts(327, 3, 5),
    services: [
      live('registration', 6, 0, 0, 4), live('login', 10, 0, 0, 0, 10),
      live('tickets', 4, 1), live('accounts', 2, 0, 2), live('devices', 5, 0, 1),
      live('nodes', 300, 2, 2, 0, 1),
    ],
  }
  const traffic = apiTraffic(report)
  assert.deepEqual(traffic.client, { ...counts(27, 1, 3), challenges: 4, other_4xx: 10 })
  assert.deepEqual(traffic.nodes, { ...counts(300, 2, 2), challenges: 0, other_4xx: 1 })
  assert.deepEqual(clientServices(report), report.services.slice(0, -1))
  assert.equal(serverErrorRatio(traffic.client), 1 / 27)
  assert.equal(serverErrorRatio(traffic.nodes), 2 / 300)
})

test('range rates weight requests across periods and exclude unattributed counts on both sides', () => {
  const traffic = apiTraffic([
    { ...counts(2, 1), services: [{ service: 'login', ...counts(2, 1) }], unclassified: null },
    { ...counts(117, 5, 4), services: [
      { service: 'nodes', ...counts(90, 2, 1) }, { service: 'tickets', ...counts(8, 0, 3) },
    ], unclassified: counts(19, 3) },
    { ...counts(50, 2), services: [], unclassified: counts(50, 2) },
  ])
  assert.deepEqual(traffic, { client: counts(10, 1, 3), nodes: counts(90, 2, 1), unclassified: counts(69, 5) })
  assert.equal(serverErrorRatio(traffic.client), 0.1)
  assert.equal(serverErrorRatio(traffic.nodes), 2 / 90)
})

test('idle clients have no rate and legacy totals cannot prove a group was idle', () => {
  const nodes = { ...counts(15), services: [{ service: 'nodes', ...counts(15) }], unclassified: null }
  const legacy = { ...counts(5), services: [], unclassified: counts(5) }
  const idle = apiTraffic([nodes])
  assert.deepEqual(observedSources(idle), ['client', 'nodes'])
  assert.equal(serverErrorRatio(idle.client), undefined)
  assert.deepEqual(observedSources(apiTraffic([nodes, legacy])), ['nodes', 'unclassified'])
  assert.deepEqual(observedSources(apiTraffic([legacy])), ['unclassified'])
})

function period(start, services, unclassified = null) {
  const total = counts(0)
  for (const row of [...services, unclassified]) {
    if (row) for (const key of Object.keys(total)) total[key] += row[key]
  }
  return { start, api: { ...total, services, unclassified, accounts_created: 0 } }
}

test('client and node errors have independent peaks, samples and range denominators', () => {
  const login = period(3600, [{ service: 'login', ...counts(1, 1) }])
  const reports = period(7200, [{ service: 'nodes', ...counts(1000, 2) }])
  for (const periods of [[login, reports], [reports, login]]) {
    const issues = historyHighlights(historySeries({ periods }, 'hours', 'fleet'))
    assert.deepEqual(issues.map(item => [item.source, item.peak.start, item.service, serverErrorRatio(item.rangeCounts)]),
      [['client', 3600, 'login', 1], ['nodes', 7200, undefined, 0.002]])
    assert.deepEqual(issues.map(item => item.peakCounts), [counts(1, 1), counts(1000, 2)])
  }
})

test('simultaneous errors and older totals remain separate even across a mixed UTC day', () => {
  const first = period(0, [{ service: 'login', ...counts(10, 3) }])
  const second = period(86400, [
    { service: 'login', ...counts(5, 1) }, { service: 'registration', ...counts(10, 2) },
    { service: 'nodes', ...counts(500, 4) },
  ], counts(120, 6))
  const series = historySeries({ periods: [second, first] }, 'days', 'fleet')
  const issues = historyHighlights(series)
  assert.deepEqual(issues.map(item => item.source), ['client', 'nodes', 'unclassified'])
  assert.deepEqual(issues.map(item => item.peak.start), [86400, 86400, 86400])
  assert.deepEqual(issues.map(item => item.rangeCounts), [counts(25, 6), counts(500, 4), counts(120, 6)])
  assert.deepEqual(issues[0].peakCounts, counts(15, 3))
  assert.equal(issues[0].service, undefined)
  assert.equal(summarize(series).values.errors, 16)
})

test('restrictions retain per-source peaks without producing service incidents', () => {
  const first = period(0, [{ service: 'accounts', ...counts(7, 0, 4) }])
  const second = period(3600, [{ service: 'nodes', ...counts(15, 0, 5) }], counts(2, 0, 1))
  const series = historySeries({ periods: [first, second] }, 'hours', 'fleet')
  const { api, values } = summarize(series)
  assert.equal(values.limited, 10)
  assert.deepEqual(historyHighlights(series), [])
  assert.equal(api.limits.client.peak.start, 0)
  assert.equal(api.limits.nodes.peak.start, 3600)
  assert.equal(api.limits.unclassified.counts.rate_limited, 1)
})
