import assert from 'node:assert/strict'
import test from 'node:test'
import { applyPolicy, cachedNode, nodeObserved, policySaved } from '../network/fleet/cache.ts'

const node = { spec: { node_key: 'A' }, state: 'active', version: 1, anonymous: true }
const other = { ...node, spec: { node_key: 'B' } }
const receipt = { ...node, version: 2, anonymous: false }
const delivered = { state: 'delivered', delivered_at_ms: 800 }
const initial = {
  receivedAt: 1000, fleetInvalidated: false,
  directory: { generation: 1, serial: 1, digest: 'first', kv_delivery: delivered, keys: ['A', 'B'] },
  node_page: { entries: [node, other], next_cursor: null },
}
const nextDirectory = {
  generation: 1, serial: 2, digest: 'second', kv_delivery: { state: 'pending' }, keys: ['A'],
}

test('a policy receipt survives an unrelated directory change without reverting delivery', () => {
  const refreshed = { ...initial, directory: nextDirectory }
  const result = policySaved(refreshed, receipt)
  assert.deepEqual(result.node_page.entries, [receipt, other])
  assert.deepEqual(result.directory, nextDirectory)
  assert.equal(result.receivedAt, initial.receivedAt)
  assert.deepEqual(initial.node_page.entries, [node, other])
})

test('a delayed policy receipt cannot replace a newer heartbeat, policy or selection', () => {
  const latest = { ...receipt, report: { reported_at: 45 }, report_stale: false }
  assert.equal(applyPolicy(latest, receipt), latest)
  assert.equal(applyPolicy(latest, node), latest)
  assert.equal(applyPolicy(other, receipt), other)
})

test('a changed directory invalidates the list without mixing revisions', () => {
  const sample = { node: receipt, directory: { ...nextDirectory, listed: true } }
  const result = nodeObserved(initial, 'A', sample)
  assert.equal(result.fleetInvalidated, true)
  assert.equal(cachedNode(result, 'B'), undefined)
  assert.equal(result.directory, initial.directory)
  assert.equal(result.node_page, initial.node_page)
})

test('same-head observations update delivery without changing list coverage or age', () => {
  const detail = cachedNode(initial, 'A')
  const directory = { ...detail.directory, kv_delivery: { state: 'unavailable' } }
  const result = nodeObserved(initial, 'A', { node: receipt, directory })
  assert.deepEqual(cachedNode(result, 'A'), { node: receipt, directory })
  assert.equal(result.receivedAt, initial.receivedAt)
  const outside = { ...node, spec: { node_key: 'C' } }
  const recovered = nodeObserved(result, 'C', { node: outside, directory: { ...detail.directory, listed: false } })
  assert.deepEqual(recovered.directory, initial.directory)
  assert.deepEqual(recovered.node_page.entries, [receipt, other])
})

test('a missing cached node invalidates the list, an unknown direct URL does not', () => {
  assert.equal(nodeObserved(initial, 'B', null).fleetInvalidated, true)
  assert.equal(nodeObserved(initial, 'C', null), initial)
})
