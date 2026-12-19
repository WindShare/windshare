import assert from 'node:assert/strict'
import test from 'node:test'
import { nodeHealth, policyConfirmed, reportedPolicyVersion, summarizeNodes } from '../network/fleet/health.ts'

function node({ key = 'relay', state = 'active', roles = ['relay'], stale = false, anonymous = true, load = {}, build, bps, refusals = 0, capacity = 200 } = {}) {
  return {
    spec: { node_key: key, roles, capacity_mbps: capacity }, state, anonymous, policy_version: 3, report_stale: stale,
    report: load === null ? null : {
      build, interval: bps === undefined ? undefined : { average_egress_bps: bps, seconds: 60, admission_refusals: refusals },
      load: { applied_policy_version: 3, active_sessions: 2, resident_shares: 4, ...load },
    },
  }
}

const pool = { in_use: 1, limit: 20, authenticated_limit: 18, anonymous_limit: 16, refusals: 100 }
const connections = { senders: pool, receivers: pool, controls: pool, attempt_rate_refusals: 50 }

test('only fresh relays contribute load, including draining and dual-role nodes', () => {
  const summary = summarizeNodes([
    node({ key: 'canary', state: 'canary', roles: ['stun', 'relay'] }),
    node({ state: 'draining' }),
    node({ roles: ['stun'] }),
    node({ stale: true }),
    node({ load: null }),
    node({ state: 'disabled' }),
    node({ state: 'disabled', load: null }),
  ], ['canary', 'outside-page'])
  assert.equal(summary.listedCount, 1)
  assert.equal(summary.enabled, 5)
  assert.equal(summary.fresh, 3)
  assert.equal(summary.relays, 4)
  assert.equal(summary.reportingRelays, 2)
  assert.deepEqual(summary.load, { sessions: 4, residentShares: 8 })
  assert.deepEqual(summary.counts, { heartbeatOverdue: 1, awaitingReport: 1, recentRefusals: 0, connectionPressure: 0, policySyncPending: 0 })
})

test('disabling a node needs an applied policy report for confirmation without keeping it in health counts', () => {
  const disabled = node({ state: 'disabled', load: { applied_policy_version: 2 } })
  assert.equal(reportedPolicyVersion(disabled), 2)
  assert.equal(policyConfirmed(disabled), false)
  assert.deepEqual(nodeHealth(disabled).issues, [])
  assert.equal(policyConfirmed(node({ state: 'disabled' })), true)
  for (const load of [null, { applied_policy_version: 0 }]) {
    const unconfirmed = node({ state: 'disabled', load })
    assert.equal(reportedPolicyVersion(unconfirmed), null)
    assert.equal(policyConfirmed(unconfirmed), false)
  }
})

test('unknown relay load is distinct from a reported zero', () => {
  assert.equal(summarizeNodes([], []).load, null)
  assert.equal(summarizeNodes([node({ roles: ['stun'] }), node({ stale: true })], []).load, null)
  const idle = node({ load: { active_sessions: 0, resident_shares: 0 } })
  assert.deepEqual(summarizeNodes([idle], []).load, { sessions: 0, residentShares: 0 })
})

test('bandwidth has its own coverage and only includes fresh relay samples', () => {
  const summary = summarizeNodes([
    node({ bps: 186_000_000, roles: ['relay', 'stun'] }),
    node({ bps: 120_000_000, state: 'draining', capacity: 500 }),
    node({ bps: 80_000_000, state: 'canary', capacity: 1_000 }),
    node(),
    node({ bps: 1, roles: ['stun'] }),
    node({ bps: 2, state: 'disabled' }),
    node({ bps: 3, stale: true }),
  ], [])
  assert.equal(summary.relays, 5)
  assert.equal(summary.reportingRelays, 4)
  assert.deepEqual(summary.bandwidth, { bps: 386_000_000, sampledRelays: 3 })
  assert.deepEqual(summary.rows.map(row => row.egress?.utilization ?? null), [0.93, 0.24, 0.08, null, null, null, null])
})

test('an absent sample, idle, low traffic and rates above capacity remain distinct', () => {
  assert.equal(summarizeNodes([node()], []).bandwidth, null)
  assert.deepEqual(summarizeNodes([node({ bps: 0 })], []).bandwidth, { bps: 0, sampledRelays: 1 })
  assert.deepEqual(summarizeNodes([node({ bps: 1 }), node({ bps: 2 })], []).bandwidth, { bps: 3, sampledRelays: 2 })
  assert.equal(nodeHealth(node({ bps: 250_000_000 })).egress.utilization, 1.25)
})

test('simultaneous limits count once per relay and can coexist with pending policy', () => {
  const full = { ...pool, in_use: pool.limit }
  const load = { applied_policy_version: 2, connections: { ...connections, senders: full, controls: full } }
  const summary = summarizeNodes([node({ load }), node({ load, stale: true }), node({ load, state: 'disabled' })], [])
  assert.deepEqual(summary.rows.map(row => row.limitedPools), [['senders', 'controls'], [], []])
  assert.deepEqual(summary.counts, { heartbeatOverdue: 1, awaitingReport: 0, recentRefusals: 0, connectionPressure: 1, policySyncPending: 1 })
  assert.deepEqual(nodeHealth(node({ roles: ['stun'], load })).issues, ['policySyncPending'])
})

test('only positive deltas from fresh relay intervals count as recent refusals, independently of pressure', () => {
  const refused = { bps: 0, refusals: 7 }
  const full = { connections: { ...connections, controls: { ...pool, in_use: pool.limit } } }
  const lifetime = { admission_refusals: 10_000, connections }
  const summary = summarizeNodes([
    node({ ...refused, load: lifetime }),
    node({ ...refused, state: 'draining', load: full }),
    node({ bps: 0, load: lifetime }),
    node({ load: lifetime }),
    node({ ...refused, stale: true }),
    node({ ...refused, state: 'disabled' }),
    node({ ...refused, roles: ['stun'] }),
  ], [])
  assert.equal(summary.counts.recentRefusals, 2)
  assert.equal(summary.counts.connectionPressure, 1)
  assert.deepEqual(summary.rows[0].issues, ['recentRefusals'])
  assert.deepEqual(summary.rows[1].issues, ['connectionPressure', 'recentRefusals'])
  assert.deepEqual(summary.rows.map(row => row.interval?.admission_refusals ?? null), [7, 7, 0, null, null, null, null])
})

test('pool pressure follows applicable admission thresholds, independent of past refusals', () => {
  const issues = (in_use, anonymous) => nodeHealth(node({
    anonymous, load: { connections: { ...connections, receivers: { ...pool, in_use } } },
  })).issues
  assert.deepEqual(issues(1, true), [])
  assert.deepEqual(issues(16, true), ['connectionPressure'])
  assert.deepEqual(issues(16, false), [])
  assert.deepEqual(issues(18, false), ['connectionPressure'])
})

test('public connections can exhaust either the sender reserve or total capacity', () => {
  const issues = (senders, receivers) => nodeHealth(node({ load: { connections: {
    ...connections, public: { senders, receivers, sender_limit: 6, limit: 8, refusals: 3 },
  } } })).issues
  assert.deepEqual(issues(5, 2), [])
  assert.deepEqual(issues(6, 0), ['connectionPressure'])
  assert.deepEqual(issues(1, 7), ['connectionPressure'])
})

test('running versions ignore release tags and exclude historical reports', () => {
  const build = { commit: 'abc' }
  const summary = summarizeNodes([node({ build }), node({ build: { ...build, release: 'v1' } }),
    node({ build: { ...build, dirty: true } }), node({ stale: true, build: { commit: 'def' } })], [])
  assert.equal(summary.versionCount, 2)
})
