import assert from 'node:assert/strict'
import test from 'node:test'
import { apiTraffic, clientServices, observedSources, serverErrorRatio } from '../network/trends/api-traffic.ts'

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
