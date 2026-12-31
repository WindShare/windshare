import assert from 'node:assert/strict'
import test from 'node:test'
import { clientOrigin } from '../network/trends/api-summary.ts'
import { apiTraffic, clientServices, serverErrorRatio } from '../network/trends/api-traffic.ts'
import { historyHighlights } from '../network/trends/highlights.ts'
import { historySeries, liveSeries, summarize } from '../network/trends/series.ts'

function counts(requests, server_errors = 0, rate_limited = 0) {
  return { requests, server_errors, rate_limited }
}

function live(service, requests, errors = 0, limited = 0, challenges = 0, other_4xx = 0) {
  return { service, ...counts(requests, errors, limited), challenges, other_4xx }
}

test('a failed login stays at 100% alongside fifteen successful node reports', () => {
  const traffic = apiTraffic([{
    total: counts(16, 1), services: [live('nodes', 15), live('login', 1, 1)],
  }])
  assert.equal(serverErrorRatio(traffic.client), 1)
  assert.equal(serverErrorRatio(traffic.nodes), 0)
  assert.deepEqual(Object.keys(traffic), ['client', 'nodes'])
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
  const traffic = apiTraffic([report])
  assert.deepEqual(traffic.client, { ...counts(27, 1, 3), challenges: 4, other_4xx: 10 })
  assert.deepEqual(traffic.nodes, { ...counts(300, 2, 2), challenges: 0, other_4xx: 1 })
  assert.deepEqual(clientServices(report), report.services.slice(0, -1))
  assert.equal(serverErrorRatio(traffic.client), 1 / 27)
  assert.equal(serverErrorRatio(traffic.nodes), 2 / 300)
})

test('range rates weight requests by source and exclude idle clients from ratios', () => {
  const nodes = { service: 'nodes', ...counts(90, 2, 1) }
  const traffic = apiTraffic([
    { services: [{ service: 'login', ...counts(2, 1) }] },
    { services: [nodes, { service: 'tickets', ...counts(8, 0, 3) }] },
  ])
  assert.deepEqual(traffic, { client: counts(10, 1, 3), nodes: counts(90, 2, 1) })
  assert.equal(serverErrorRatio(traffic.client), 0.1)
  assert.equal(serverErrorRatio(traffic.nodes), 2 / 90)
  assert.equal(serverErrorRatio(apiTraffic([{ services: [nodes] }]).client), undefined)
})

function period(start, services) {
  const total = counts(0)
  for (const row of services) for (const key of Object.keys(total)) total[key] += row[key]
  return { start, api: { ...total, services, accounts_created: 0 } }
}

function minute(start, ...services) {
  const { api } = period(start, services)
  const total = { challenges: 0, other_4xx: 0 }
  for (const row of services) {
    total.challenges += row.challenges
    total.other_4xx += row.other_4xx
  }
  return { first_second: start, last_second: start + 59, requests: api.requests, server_errors: api.server_errors,
    rate_limited: api.rate_limited, accounts_created: 0, services, ...total }
}

test('swapping live failures moves the source peaks while all combined totals remain unchanged', () => {
  const failure = (start, client) => minute(start, live('login', 1, Number(client)), live('nodes', 15, Number(!client)))
  const samples = reversed => liveSeries({ minutes: [null, failure(101, !reversed), minute(161), failure(221, reversed)] }, 1)
  const series = samples(false)
  const first = summarize(series)
  const second = summarize(samples(true))
  assert.deepEqual(first.values, second.values)
  assert.deepEqual(first.api.totals, second.api.totals)
  assert.deepEqual(first.api.errors.map(({ source, peak }) => [source, peak.start]), [['client', 101], ['nodes', 221]])
  assert.deepEqual(second.api.errors.map(({ source, peak }) => [source, peak.start]), [['client', 221], ['nodes', 101]])
  assert.equal(first.api.clientErrorOrigin, 'login')
  assert.equal(serverErrorRatio(first.api.errors[0].counts), 1)
  assert.equal(series.points[0], null)
  assert.equal(series.points[1].values.clientRequests, 1)
  assert.equal(series.points[1].values.nodeRequests, 15)
  assert.equal(series.points[2].values.clientRequests, 0)
  assert.deepEqual(series.points[2].api.services, [])
})

test('live restrictions keep separate peaks and minute-only details without raising failures', () => {
  const minutes = [minute(60, live('registration', 5, 0, 2, 3)), minute(120, live('nodes', 8, 0, 6)),
    minute(180, live('login', 9, 0, 2, 0, 7))]
  const { api } = summarize(liveSeries({ minutes }, 0))
  assert.deepEqual(api.errors, [])
  assert.equal(api.limits.client.peak.start, 180)
  assert.equal(api.limits.nodes.peak.start, 120)
  assert.deepEqual(clientServices(api.limits.client.peak.api), [live('login', 9, 0, 2, 0, 7)])
  assert.deepEqual(api.totals.client, { ...counts(14, 0, 4), challenges: 3, other_4xx: 7 })
})

test('a minute attributes each outcome independently and keeps shared errors at source level', () => {
  const point = minute(60, live('registration', 5, 0, 2), live('login', 3, 1), live('nodes', 9, 1, 1))
  assert.equal(clientOrigin([point], 'server_errors'), 'login')
  assert.equal(clientOrigin([point], 'rate_limited'), 'registration')
  point.services.push(live('tickets', 4, 1))
  assert.equal(clientOrigin([point], 'server_errors'), undefined)
})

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

test('simultaneous client and node errors remain separate across UTC days', () => {
  const first = period(0, [{ service: 'login', ...counts(10, 3) }])
  const second = period(86400, [
    { service: 'login', ...counts(5, 1) }, { service: 'registration', ...counts(10, 2) },
    { service: 'nodes', ...counts(500, 4) },
  ])
  const series = historySeries({ periods: [second, first] }, 'days', 'fleet')
  const issues = historyHighlights(series)
  assert.deepEqual(issues.map(item => item.source), ['client', 'nodes'])
  assert.deepEqual(issues.map(item => item.peak.start), [86400, 86400])
  assert.deepEqual(issues.map(item => item.rangeCounts), [counts(25, 6), counts(500, 4)])
  assert.deepEqual(issues[0].peakCounts, counts(15, 3))
  assert.equal(issues[0].service, undefined)
  assert.equal(summarize(series).values.errors, 10)
})

test('restrictions retain per-source peaks without producing service incidents', () => {
  const first = period(0, [{ service: 'accounts', ...counts(7, 0, 4) }])
  const second = period(3600, [{ service: 'nodes', ...counts(15, 0, 5) }])
  const series = historySeries({ periods: [first, second] }, 'hours', 'fleet')
  const { api, values } = summarize(series)
  assert.equal(values.limited, 9)
  assert.deepEqual(historyHighlights(series), [])
  assert.equal(api.limits.client.peak.start, 0)
  assert.equal(api.limits.nodes.peak.start, 3600)
})
