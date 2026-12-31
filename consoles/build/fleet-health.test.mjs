import assert from 'node:assert/strict'
import test from 'node:test'
import { nodeHealth, policyConfirmed, reportedPolicyVersion, summarizeNodes } from '../network/fleet/health.ts'
import { currentHealth } from '../network/overview/health.ts'

function node({
  key = 'relay', zone = 'global', state = 'active', admission = 'accepting', roles = ['relay'],
  stale = false, anonymous = true, load = {}, build, bps, refusals = 0, breakdown, capacity = 200,
} = {}) {
  return {
    spec: { node_key: key, zone, roles, capacity_mbps: capacity }, state, admission, anonymous, policy_version: 3, report_stale: stale,
    report: load === null ? null : {
      build, interval: bps === undefined ? undefined : {
        average_egress_bps: bps, seconds: 60, admission_refusals: refusals, connection_refusals: breakdown,
      },
      load: { applied_policy_version: 3, active_sessions: 2, resident_shares: 4, ...load },
    },
  }
}

const pool = { in_use: 1, limit: 20, standard_limit: 18, anonymous_limit: 16, refusals: 100 }
const connections = { senders: pool, receivers: pool, controls: pool, attempt_rate_refusals: 50 }

const idleRelay = {
  bps: 0, load: { connections }, breakdown: { senders: 0, receivers: 0, controls: 0, attempt_rate: 0 },
}

const sampledAt = 10_000
const operationFor = { accounts: 'account_set_password', login: 'account_login', nodes: 'node_report_usage' }
function overview({ relays = [node(idleRelay)], listed = ['relay'], api = {}, lastError, minutes = Array(15).fill({}), ...changes } = {}) {
  const directory = { validity: 'current', expiring_certificates: { directory: null, ticket: null } }
  const { service = 'login', ...counts } = api
  const total = { requests: 100, server_errors: 0, rate_limited: 0, challenges: 0, other_4xx: 0, ...counts }
  const last_errors = total.server_errors
    ? [{ service, operation: operationFor[service], at: sampledAt, count: total.server_errors, subsequent_successes: 0, ...lastError }] : []
  return currentHealth({
    summary: summarizeNodes(relays, listed), complete: true, stale: false, directory,
    head: { kv_delivery: { state: 'delivered' } },
    activity: { total, services: [{ service, ...total }], window_seconds: 900,
      sampled_at: sampledAt, last_errors, minutes }, ...changes,
  })
}

test('healthy reporting relays do not require client traffic', () => {
  const idle = overview({ api: { service: 'nodes', requests: 15 } })
  assert.equal(idle.status, 'success')
  assert.equal(idle.scope, 'nodes')
  assert.equal(idle.api.client.requests, 0)
  assert.equal(idle.api.nodes.requests, 15)
  assert.equal(overview({ api: { other_4xx: 100 } }).status, 'success')
})

test('gaps in activity limit the health conclusion to the current node reports', () => {
  // Receipts at 12:12:59, 12:14:00 and 12:14:59 skip a UTC minute without a missed heartbeat.
  const minutes = [...Array(13).fill({ requests: 1 }), null, { requests: 2 }]
  for (const changes of [
    { minutes, api: { service: 'nodes', requests: 15 } },
    { minutes },
    { minutes: [...Array(14).fill(null), {}] },
    { minutes: Array(15).fill(null), api: { requests: 0 } },
  ]) {
    const health = overview(changes)
    assert.equal(health.status, 'success')
    assert.equal(health.scope, 'nodes')
    assert.equal(health.observation, undefined)
  }
  assert.equal(overview({ minutes: [...Array(14).fill({}), null] }).scope, 'network')
  assert.equal(overview({ minutes, api: { server_errors: 1 } }).status, 'error')
  assert.equal(overview({ minutes, relays: [node({ stale: true })] }).status, 'warning')
})

test('missing or stale current observations cannot establish health', () => {
  const cached = overview({ stale: true, relays: [node({ stale: true })], api: { server_errors: 1 } })
  assert.equal(cached.status, undefined)
  assert.equal(cached.observation, 'stale')
  assert.deepEqual(cached.issues, [])
  assert.deepEqual(cached.pastErrors, [])
  assert.deepEqual(overview({ complete: false }).regions, [])
  assert.equal(overview({ relays: [] }).observation, 'noRelays')
  for (const changes of [{ relays: [node({ load: null })] }, { complete: false }]) {
    assert.equal(overview(changes).observation, 'incomplete')
    assert.notEqual(overview(changes).status, 'success')
  }
})

test('first heartbeats and missing refusal counters qualify only their own metrics', () => {
  const first = overview({ relays: [node()], api: { service: 'nodes' } })
  assert.equal(first.status, 'success')
  assert.equal(first.scope, 'nodes')
  assert.equal(first.observation, undefined)
  assert.equal(first.coverage.reporting, 1)
  assert.equal(first.coverage.sampled, 0)

  const relays = [node({ ...idleRelay, breakdown: undefined })]
  const partial = overview({ relays })
  assert.equal(partial.status, 'success')
  assert.equal(partial.scope, 'network')
  assert.equal(partial.coverage.sampled, 1)
  assert.equal(partial.coverage.refusalSamples, 0)
  const mixed = overview({ relays: [...relays, node({ ...idleRelay, key: 'second' })], listed: ['relay', 'second'] })
  assert.equal(mixed.coverage.refusalSamples, 1)
  assert.equal(mixed.coverage.sampled, 2)
  assert.equal(mixed.status, 'success')
  assert.equal(overview({ relays, api: { server_errors: 1 } }).status, 'error')
  assert.equal(overview({ relays: [node({ bps: 0, refusals: 1 })] }).status, 'warning')
})

test('only failures in the last minute raise an API alert, regardless of later traffic', () => {
  const api = { service: 'accounts', server_errors: 1 }
  const incident = (age, successes) => overview({
    api, lastError: { at: sampledAt - age, subsequent_successes: successes },
  })
  assert.equal(overview({ api, complete: false }).status, 'error')
  const recent = incident(59, 50)
  assert.equal(recent.status, 'error')
  assert.equal(recent.issues[0].error.subsequent_successes, 50)
  assert.deepEqual(recent.pastErrors, [])
  for (const successes of [0, 1, 2, 50]) {
    const past = incident(60, successes)
    assert.equal(past.status, 'success')
    assert.equal(past.scope, 'nodes')
    assert.deepEqual(past.issues, [])
    assert.equal(past.pastErrors[0].subsequent_successes, successes)
    assert.equal(past.api.client.server_errors, 1)
  }
})

test('an older burst stays first in history even if another operation in the same service failed later', () => {
  const last_errors = [
    { operation: 'account_set_nickname', at: sampledAt - 61, count: 1, subsequent_successes: 0 },
    { operation: 'account_set_password', at: sampledAt - 360, count: 100, subsequent_successes: 2 },
  ].map(error => ({ service: 'accounts', ...error }))
  const total = { requests: 150, server_errors: 101, rate_limited: 0, challenges: 0, other_4xx: 0 }
  const health = overview({ activity: {
    sampled_at: sampledAt, window_seconds: 900, minutes: Array(15).fill({}), last_errors,
    total, services: [{ service: 'accounts', ...total }],
  } })
  assert.equal(health.scope, 'nodes')
  assert.equal(health.api.client.server_errors, 101)
  assert.deepEqual(health.pastErrors, [
    { ...last_errors[1], minutesAgo: 6 },
    { ...last_errors[0], minutesAgo: 1 },
  ])
})

test('concurrent failures keep both sources in reach and group nodes by reason', () => {
  const relays = [node({ key: 'silent', stale: true }), node({ ...idleRelay, bps: 170_000_000 }),
    node({ ...idleRelay, key: 'busy', bps: 180_000_000 })]
  const errors = [
    { service: 'login', at: sampledAt - 45, subsequent_successes: 1 },
    { service: 'accounts', at: sampledAt - 75, subsequent_successes: 2 },
    { service: 'nodes', at: sampledAt - 30, subsequent_successes: 0 },
  ].map(error => ({ ...error, count: 1, operation: operationFor[error.service] }))
  const services = errors.map(({ service }) => ({
    service, requests: 10, server_errors: 1, rate_limited: 0, challenges: 0, other_4xx: 0,
  }))
  const health = overview({ relays, activity: {
    last_errors: errors, sampled_at: sampledAt, services, window_seconds: 900, minutes: Array(15).fill({}),
    total: { requests: 30, server_errors: 3, rate_limited: 0, challenges: 0, other_4xx: 0 },
  } })
  assert.equal(health.status, 'error')
  assert.equal(health.issues[0].error.operation, 'node_report_usage')
  assert.deepEqual(health.issues[1], { kind: 'node', reason: 'heartbeatOverdue', affected: relays[0].spec })
  assert.equal(health.issues[2].error.operation, 'account_login')
  assert.deepEqual(health.issues[3], { kind: 'node', reason: 'highEgress', affected: 2 })
  assert.deepEqual(health.pastErrors.map(error => error.operation), ['account_set_password'])
  assert.equal(health.api.client.server_errors, 2)
  assert.equal(health.api.nodes.server_errors, 1)
  assert.equal(health.coverage.reporting, 2)
  assert.equal(health.coverage.relays, 3)
})

test('throttling stays separate and past failures remain inspectable with incomplete data', () => {
  for (const service of ['accounts', 'login', 'nodes']) {
    const api = { service, rate_limited: 1 }
    const result = overview({ api })
    assert.equal(result.status, 'success')
    assert.equal(result.api[service === 'nodes' ? 'nodes' : 'client'].rate_limited, 1)
    const failed = overview({ api: { ...api, server_errors: 2 }, complete: false, lastError: { at: sampledAt - 840 } })
    assert.equal(failed.status, undefined)
    assert.equal(failed.observation, 'incomplete')
    assert.deepEqual(failed.issues, [])
    assert.equal(failed.pastErrors[0].service, service)
    assert.equal(failed.pastErrors[0].count, 2)
    assert.equal(failed.pastErrors[0].minutesAgo, 14)
  }
})

test('only a complete roster can establish a regional admission gap', () => {
  const cn = { key: 'cn', zone: 'cn', ...idleRelay }
  for (const issue of [{ state: 'canary' }, { state: 'draining' }, { admission: 'disabled' }]) {
    const regional = { relays: [node(idleRelay), node({ ...cn, ...issue })], listed: ['relay', 'cn'] }
    assert.equal(overview(regional).status, 'error')
    assert.equal(overview({ ...regional, complete: false }).observation, 'incomplete')
    assert.equal(overview({ ...regional, api: { rate_limited: 1 } }).status, 'error')
  }
  assert.equal(overview({ listed: [] }).status, 'error')
  assert.equal(overview({ relays: [node({ stale: true })] }).status, 'warning')
  assert.deepEqual(overview({ stale: true }).regions, [])
})

test('health distinguishes capacity evidence, refusal counters and directory lifecycle', () => {
  const status = changes => overview({ relays: [node({ ...idleRelay, ...changes })] }).status
  assert.equal(status({ bps: 180_000_000 }), 'warning')
  assert.equal(status({ breakdown: { ...idleRelay.breakdown, controls: 1 } }), 'warning')
  assert.equal(status({ load: { connections: { ...connections, receivers: { ...pool, in_use: 16 } } } }), 'warning')
  assert.equal(overview({ head: { kv_delivery: { state: 'failed' } } }).status, 'warning')
  assert.equal(overview({ head: { kv_delivery: { state: 'pending' } } }).publicationIssue, 'publishing')
  const directory = { validity: 'current', expiring_certificates: { directory: null, ticket: 12 } }
  assert.equal(overview({ directory }).status, 'warning')
  assert.equal(overview({ directory: { ...directory, validity: 'expired' } }).status, 'error')
})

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
  assert.deepEqual(summary.load, { reportingRelays: 2, sessions: 4, residentShares: 8 })
  assert.deepEqual(summary.counts, { heartbeatOverdue: 1, highEgress: 0, awaitingReport: 1, recentRefusals: 0, connectionPressure: 0, policySyncPending: 0 })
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
  assert.deepEqual(summarizeNodes([idle], []).load, { reportingRelays: 1, sessions: 0, residentShares: 0 })
})

test('sender slots distinguish missing pools from idle listeners and need no interval', () => {
  const load = { connections: { ...connections, senders: { ...pool, in_use: 0 } } }
  const summary = summarizeNodes([
    node({ zone: 'cn', bps: 0 }),
    node({ load }),
    node({ load, stale: true }),
    node({ load, state: 'disabled' }),
    node({ load, roles: ['stun'] }),
    node({ load: null }),
  ], [])
  assert.equal(summarizeNodes([node()], []).senderSlots, null)
  assert.equal(summary.load.reportingRelays, 2)
  assert.deepEqual(summary.rows.map(row => row.senderPool), [null, load.connections.senders, null, null, null, null])
  assert.deepEqual(summary.senderSlots, { reportingRelays: 1, in_use: 0, limit: 20 })
  assert.equal(summary.zones[0].senderSlots, null)
  assert.deepEqual(summary.zones[1].senderSlots, summary.senderSlots)
})

test('sender totals include reserves and existing connections across zones without pooling admission thresholds', () => {
  const busy = { ...pool, in_use: 400, limit: 512, standard_limit: 448, anonymous_limit: 384 }
  const load = { connections: { ...connections, senders: busy } }
  const summary = summarizeNodes([
    node({ zone: 'cn', anonymous: false, load }),
    node({ state: 'draining', load: { connections } }),
    node({ state: 'canary', roles: ['relay', 'stun'], load }),
  ], [])
  assert.deepEqual(summary.rows[0].issues, [])
  assert.deepEqual(summary.rows[2].limitedPools, ['senders'])
  assert.deepEqual(summary.zones[0].senderSlots, { reportingRelays: 1, in_use: 400, limit: 512 })
  assert.deepEqual(summary.zones[1].senderSlots, { reportingRelays: 2, in_use: 401, limit: 532 })
  assert.deepEqual(summary.senderSlots, { reportingRelays: 3, in_use: 801, limit: 1044 })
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
  assert.equal(summary.load.reportingRelays, 4)
  assert.deepEqual(summary.intervals, { bps: 386_000_000, sampledRelays: 3, refusals: 0 })
  assert.deepEqual(summary.rows.map(row => row.egress?.utilization ?? null), [0.93, 0.24, 0.08, null, null, null, null])
})

test('high egress uses the current relay interval and a strict 80% threshold, independent of refusals', () => {
  const atLimit = 160_000_000
  const busy = { bps: atLimit + 1 }
  const summary = summarizeNodes([
    node({ bps: atLimit }), node(busy), node({ ...busy, state: 'draining' }),
    node({ ...busy, state: 'disabled' }), node({ ...busy, stale: true }), node({ ...busy, roles: ['stun'] }),
    node({ bps: 0, refusals: 1 }), node(),
  ], [])
  assert.equal(summary.counts.highEgress, 2)
  assert.deepEqual(summary.rows.map(row => row.issues.includes('highEgress')),
    [false, true, true, false, false, false, false, false])
})

test('an absent sample, idle, low traffic and rates above capacity remain distinct', () => {
  assert.equal(summarizeNodes([node()], []).intervals, null)
  assert.deepEqual(summarizeNodes([node({ bps: 0 })], []).intervals, { bps: 0, sampledRelays: 1, refusals: 0 })
  assert.deepEqual(summarizeNodes([node({ bps: 1 }), node({ bps: 2 })], []).intervals, { bps: 3, sampledRelays: 2, refusals: 0 })
  assert.equal(nodeHealth(node({ bps: 250_000_000 })).egress.utilization, 1.25)
})

test('a draining zone loses primary admission even with every heartbeat fresh', () => {
  const summary = summarizeNodes([
    node({ key: 'one', state: 'draining', zone: 'cn', bps: 32_000_000, load: { active_sessions: 12 } }),
    node({ key: 'two', bps: 107_000_000, refusals: 3 }),
    node({ key: 'three', bps: 20_000_000 }),
    node({ key: 'four', zone: 'cn', state: 'canary', roles: ['stun', 'relay'], bps: 0, load: { active_sessions: 0 } }),
  ], ['one', 'two', 'three', 'four'])
  assert.equal(summary.fresh, summary.enabled)
  const [cn, global] = summary.zones
  assert.equal(cn.zone, 'cn')
  assert.deepEqual(cn.primary, { total: 1, confirmed: 0, missing: 0 })
  assert.deepEqual(cn.canary, { total: 1, confirmed: 1, missing: 0 })
  assert.equal(cn.load.sessions, 12)
  assert.deepEqual(cn.intervals, { sampledRelays: 2, bps: 32_000_000, refusals: 0 })
  assert.equal(global.zone, 'global')
  assert.deepEqual(global.primary, { total: 2, confirmed: 2, missing: 0 })
  assert.deepEqual(global.intervals, { sampledRelays: 2, bps: 127_000_000, refusals: 3 })
  assert.equal(summary.intervals.bps, cn.intervals.bps + global.intervals.bps)
})

test('both tiers require directory membership, acceptance and a fresh matching policy', () => {
  for (const state of ['active', 'canary']) {
    const relay = (key, options) => node({ key, state, ...options })
    const { zones, counts } = summarizeNodes([
      relay('ready', { anonymous: false, bps: 0, refusals: 2 }),
      relay('unlisted', { bps: 1, refusals: 3 }),
      relay('closed', { admission: 'draining' }),
      relay('behind', { load: { applied_policy_version: 2 } }),
      relay('ahead', { load: { applied_policy_version: 4 } }),
      relay('silent', { load: null }),
      relay('stale', { stale: true, bps: 100, refusals: 10 }),
      relay('stun', { roles: ['stun'] }),
      node({ key: 'disabled', state: 'disabled' }),
    ], ['ready', 'closed', 'behind', 'ahead', 'silent', 'stale', 'stun', 'disabled'])
    const zone = zones.find(row => row.zone === 'global')
    assert.deepEqual(state === 'active' ? zone.primary : zone.canary, { total: 7, confirmed: 1, missing: 2 })
    assert.equal(counts.policySyncPending, 2)
    assert.equal(zone.relays, 7)
    assert.equal(zone.load.reportingRelays, 5)
    assert.deepEqual(zone.intervals, { sampledRelays: 2, bps: 1, refusals: 5 })
  }
})

test('zone load and interval samples distinguish silence, first reports and measured zeros', () => {
  const { zones: [cn, global] } = summarizeNodes([
    node({ key: 'silent', zone: 'cn', stale: true, bps: 12 }),
    node({ key: 'first', load: { active_sessions: 0, admission_refusals: 50 } }),
  ], ['silent', 'first'])
  assert.deepEqual(cn.primary, { total: 1, confirmed: 0, missing: 1 })
  assert.equal(cn.load, null)
  assert.equal(cn.intervals, null)
  assert.equal(global.load.sessions, 0)
  assert.equal(global.intervals, null)
  assert.equal(global.primary.confirmed, 1)
  const { zones: [idle] } = summarizeNodes([node({ zone: 'cn', bps: 0, load: { admission_refusals: 50 } })], [])
  assert.deepEqual(idle.intervals, { sampledRelays: 1, bps: 0, refusals: 0 })
})

test('simultaneous limits count once per relay and can coexist with pending policy', () => {
  const full = { ...pool, in_use: pool.limit }
  const load = { applied_policy_version: 2, connections: { ...connections, senders: full, controls: full } }
  const summary = summarizeNodes([node({ load }), node({ load, stale: true }), node({ load, state: 'disabled' })], [])
  assert.deepEqual(summary.rows.map(row => row.limitedPools), [['senders', 'controls'], [], []])
  assert.deepEqual(summary.counts, { heartbeatOverdue: 1, highEgress: 0, awaitingReport: 0, recentRefusals: 0, connectionPressure: 1, policySyncPending: 1 })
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

test('connection categories can lead the total without inflating traffic or implying pressure', () => {
  const breakdown = { receivers: 2, controls: 0, attempt_rate: 9, senders: 2, public: 1 }
  const load = { connections: { ...connections, public: { senders: 0, receivers: 0, limit: 8, sender_limit: 6 } } }
  const observed = { load, breakdown, bps: 0 }
  const summary = summarizeNodes([
    node(observed), node({ ...observed, stale: true }), node({ ...observed, roles: ['stun'] }),
    node({ ...observed, state: 'disabled' }), node({ load, breakdown }), node({ load, bps: 0, refusals: 3 }),
  ], [])
  const [row, ...others] = summary.rows
  assert.deepEqual(row.connectionRefusals.active, [
    { kind: 'attempt_rate', count: 9 }, { kind: 'senders', count: 2 },
    { kind: 'receivers', count: 2 }, { kind: 'public', count: 1 },
  ])
  assert.equal(row.connectionRefusals.total, 14)
  assert.deepEqual(row.issues, ['recentRefusals'])
  assert.ok(others.every(r => r.connectionRefusals === null))
  assert.equal(summary.counts.recentRefusals, 2)
  assert.equal(summary.intervals.refusals, 3)
  assert.equal(summary.zones[1].intervals.refusals, 3)
})

test('unobserved categories stay distinct from zero and an inapplicable public ceiling', () => {
  const sample = { bps: 0, breakdown: { senders: 0, receivers: 0, controls: 0 } }
  const uncapped = nodeHealth(node({ ...sample, load: { connections } }))
  assert.deepEqual(uncapped.issues, [])
  assert.deepEqual(uncapped.connectionRefusals.active, [])
  assert.deepEqual(uncapped.connectionRefusals.all, [
    { kind: 'senders', count: 0 }, { kind: 'receivers', count: 0 }, { kind: 'controls', count: 0 },
    { kind: 'attempt_rate', count: null },
  ])
  const capped = { ...connections, public: { senders: 0, receivers: 0, limit: 8, sender_limit: 6 } }
  const health = nodeHealth(node({ ...sample, load: { connections: capped } }))
  assert.deepEqual(health.connectionRefusals.all.find(r => r.kind === 'public'), { kind: 'public', count: null })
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
