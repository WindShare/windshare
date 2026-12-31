import assert from 'node:assert/strict'
import test from 'node:test'
import { affectedService } from '../network/trends/api-summary.ts'
import { changeGroup, highlightTarget, metric, operationTarget, resolveTarget } from '../network/trends/selection.ts'

const counter = 'server_errors'
const login = { service: 'login', operation: 'account_login', at: 119 }
const activity = { minutes: [null, { first_second: 60, last_second: 119 }, { first_second: 120, last_second: 135 }] }
const api = { services: [{ service: 'login', requests: 10, server_errors: 1, rate_limited: 0 }] }
const live = { range: 'live', points: [{ start: 60, api }, { start: 120, api }] }

test('an operation belongs to its observed minute, never to a nearby or expired one', () => {
  const target = operationTarget(activity, login)
  const selected = resolveTarget(target, live)
  assert.equal(selected.point.start, 60)
  assert.equal(selected.pinned, true)
  assert.deepEqual(selected.focus.issue, { source: 'client', service: 'login', operation: 'account_login', counter })
  const expired = resolveTarget(target, { ...live, points: live.points.slice(1) })
  assert.equal(expired.pinned, false)
  assert.equal(expired.focus, undefined)
  assert.equal(expired.start, undefined)
  for (const at of [59, 136]) {
    assert.deepEqual(operationTarget(activity, { ...login, at }), metric('service'))
  }
})

test('operation context narrows service counts even when several client services failed', () => {
  const services = [
    { service: 'registration', requests: 45, server_errors: 7, rate_limited: 0 },
    { service: 'login', requests: 10, server_errors: 1, rate_limited: 0 },
    { service: 'nodes', requests: 4, server_errors: 2, rate_limited: 0 },
  ]
  const report = { services }
  const { issue } = operationTarget(activity, login)
  assert.equal(affectedService(report, issue).counts, services[1])
  assert.equal(affectedService({ services: [services[0]] }, issue), undefined)
  assert.equal(affectedService({ services: [services[0], { ...services[1], server_errors: 0 }] }, issue), undefined)
  const aggregate = affectedService(report, { source: 'client', counter })
  assert.equal(aggregate.origin, undefined)
  assert.equal(aggregate.counts.server_errors, 8)
  assert.equal(affectedService(report, { source: 'nodes', counter }).counts.server_errors, 2)
})

test('a pinned relay follows live API totals without losing its own time', () => {
  const target = changeGroup(metric('load', 60), 'service')
  assert.equal(resolveTarget(target, live).pinned, false)
  const load = resolveTarget(changeGroup(target, 'load'), live)
  assert.equal(load.pinned, true)
  assert.equal(load.point.start, 60)
})

test('an incident ranking is scoped to its period and group while manual comparisons survive group changes', () => {
  const sort = { column: 'timeoutSeconds', direction: 'descending' }
  const peak = { start: 3600 }
  const target = highlightTarget({ metric: 'timeout', group: 'load', peak, sort, timeout: { scope: 'fleet' } })
  const series = { range: 'hours', points: [peak, { start: 7200 }] }
  assert.deepEqual(resolveTarget(target, series).comparison, { kind: 'highlight', sort })
  assert.equal(resolveTarget(target, series).emphasis, 'timedOutNodes')
  const expired = resolveTarget(target, { ...series, points: series.points.slice(1) })
  assert.equal(expired.comparison.kind, 'collapsed')
  assert.equal(expired.emphasis, undefined)
  assert.equal(changeGroup(target, 'service').comparison.kind, 'collapsed')
  const comparison = { kind: 'expanded', sort }
  assert.deepEqual(changeGroup({ ...target, comparison }, 'bandwidth').comparison, comparison)
})
