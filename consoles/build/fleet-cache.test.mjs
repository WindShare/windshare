import assert from 'node:assert/strict'
import test from 'node:test'
import {
  cachedNode, committed, directoryHead, fleetObserved, fromFleet, nodeObserved, pageObserved, visibleFleet,
} from '../network/fleet/cache.ts'
import { monitor } from '../network/fleet/monitor.ts'

const a = { spec: { node_key: 'A' }, state: 'canary', policy_version: 1, anonymous: true }
const b = { ...a, spec: { node_key: 'B' } }
const delivered = { state: 'delivered', delivered_at_ms: 800 }
const first = { generation: 1, serial: 1, digest: 'first', kv_delivery: delivered }
const second = { ...first, serial: 2, digest: 'second', kv_delivery: { state: 'pending' } }
const activated = { node: { ...a, state: 'active' }, directory: { ...second, listed: true } }

function list(order, entries = [a, b], directory = first) {
  return {
    order, receivedAt: order * 1000, nodePages: 1,
    directory: { ...directory, keys: entries.filter(node => node.state !== 'disabled').map(node => node.spec.node_key) },
    node_page: { entries, next_cursor: null },
  }
}
function sample(order, value) {
  return { order, value, receivedAt: order * 1000 }
}
function receipt(confirmedOrder, value, order = confirmedOrder) {
  return { value, order, confirmedOrder, receivedAt: confirmedOrder * 1000 }
}
const initial = fromFleet(list(1))

test('activation is visible before either refresh even when admission and policy version do not change', () => {
  const cache = committed(initial, receipt(3, activated))
  const view = visibleFleet(cache)
  assert.equal(cache.invalidated, true)
  assert.equal(view.snapshot.node_page.entries[0].state, 'active')
  assert.equal(view.directoryFor('A').serial, 2)
  assert.equal(view.directoryFor('B').serial, 1)
  assert.deepEqual(cachedNode(cache, 'B').value.node, b)
  assert.equal(cache.list.receivedAt, initial.list.receivedAt)
  assert.deepEqual(cachedNode(initial, 'A').value.node, a)
  const earlier = fleetObserved(cache, list(2))
  assert.deepEqual(cachedNode(earlier, 'A').value, activated)
  assert.equal(earlier.invalidated, true)
  assert.equal(nodeObserved(cache, 'A', sample(2, null)), cache)
})

test('the shared KV status follows the signed head independently of list coverage and request order', () => {
  const changed = committed(initial, receipt(2, activated))
  assert.equal(directoryHead(changed).digest, second.digest)
  assert.equal(directoryHead(changed).kv_delivery.state, 'pending')
  assert.deepEqual(visibleFleet(changed).snapshot.directory, initial.list.directory)

  const lagging = fleetObserved(changed, list(3))
  assert.equal(directoryHead(lagging).digest, second.digest)
  assert.equal(directoryHead(lagging).kv_delivery.state, 'pending')
  assert.equal(cachedNode(lagging, 'B').value.directory.digest, first.digest)

  const unavailable = { ...second, listed: true, kv_delivery: { state: 'unavailable' } }
  const outage = nodeObserved(lagging, 'B', sample(4, { node: b, directory: unavailable }))
  assert.equal(directoryHead(outage).kv_delivery.state, 'unavailable')
  const recovered = nodeObserved(outage, 'A', sample(5, {
    ...activated, directory: { ...activated.directory, kv_delivery: delivered },
  }))
  assert.deepEqual(directoryHead(recovered).kv_delivery, delivered)
  assert.deepEqual(cachedNode(recovered, 'B').value.directory.kv_delivery, delivered)
})

test('a failed list read cannot undo a successful detail or delay a newer external disable', () => {
  const cache = committed(initial, receipt(2, activated))
  const disabled = { node: { ...a, state: 'disabled', policy_version: 2 },
    directory: { ...second, serial: 3, digest: 'third', listed: false } }
  const latest = nodeObserved(cache, 'A', sample(4, disabled))
  assert.deepEqual(cachedNode(latest, 'A').value, disabled)
  assert.deepEqual(visibleFleet(latest).listed, ['B'])
  const lateList = fleetObserved(latest, list(3, [activated.node, b], second))
  assert.deepEqual(cachedNode(lateList, 'A').value, disabled)
  assert.equal(lateList.invalidated, true)
  const confirmed = fleetObserved(lateList, list(5, [disabled.node, b], disabled.directory))
  assert.equal(confirmed.invalidated, false)
  assert.equal(confirmed.changes.size, 0)
})

test('a late policy response cannot revive a disabled node or combine it with a different directory', () => {
  const policy = { node: { ...a, anonymous: false, policy_version: 2 }, directory: { ...first, listed: true } }
  const disabled = { node: { ...a, anonymous: false, state: 'disabled', policy_version: 3 }, directory: { ...second, listed: false } }
  const latest = nodeObserved(initial, 'A', sample(2, disabled))
  const saved = committed(latest, receipt(3, policy))
  assert.deepEqual(cachedNode(saved, 'A').value, disabled)
  assert.equal(visibleFleet(saved).directoryFor('A').listed, false)
  const updated = committed(initial, receipt(3, policy))
  assert.equal(updated.invalidated, false)
  assert.deepEqual(cachedNode(updated, 'A').value.node.anonymous, false)
  assert.deepEqual(cachedNode(fleetObserved(updated, list(2)), 'A').value, policy)
})

test('a newer disable wins on both sides of policy acknowledgement without waiting for another poll', () => {
  const policy = { ...a, anonymous: false, policy_version: 2 }
  const write = receipt(5, { node: policy, directory: { ...first, listed: true } }, 2)
  const disabled = { node: { ...policy, state: 'disabled', policy_version: 3 }, directory: { ...second, listed: false } }
  const read = sample(3, disabled)
  for (const cache of [
    committed(nodeObserved(initial, 'A', read), write),
    nodeObserved(committed(initial, write), 'A', read),
  ]) {
    assert.deepEqual(cachedNode(cache, 'A').value, disabled)
    assert.deepEqual(visibleFleet(cache).listed, ['B'])
    assert.equal(cache.invalidated, true)
    assert.deepEqual(cachedNode(nodeObserved(cache, 'A', sample(4, null)), 'A').value, disabled)
  }
})

test('a policy save leaves the post-activation list free to confirm other nodes and the overview', () => {
  const activeB = { ...b, state: 'active' }
  const started = committed(initial, receipt(3, { ...activated, node: activeB }, 2))
  const policy = { ...a, anonymous: false, policy_version: 2 }
  const save = receipt(7, { node: policy, directory: activated.directory }, 5)
  const heartbeat = { ...activeB, report: { reported_at: 45 } }
  const refreshed = list(4, [a, heartbeat], second)
  for (const cache of [
    committed(fleetObserved(started, refreshed), save),
    fleetObserved(committed(started, save), refreshed),
  ]) {
    assert.equal(cache.list.receivedAt, refreshed.receivedAt)
    assert.equal(cache.list.directory.serial, second.serial)
    assert.equal(cache.invalidated, false)
    assert.deepEqual(cachedNode(cache, 'A').value.node, policy)
    assert.deepEqual(cachedNode(cache, 'B').value.node, heartbeat)
    assert.deepEqual(visibleFleet(cache).snapshot.node_page.entries, [policy, heartbeat])
    assert.deepEqual(cachedNode(nodeObserved(cache, 'A', sample(6, null)), 'A').value.node, policy)
  }
})

test('same-directory policy and heartbeat advances outrank dispatch order, unversioned misses do not', () => {
  const policy = { ...a, anonymous: false, policy_version: 2 }
  const write = receipt(6, { node: policy, directory: { ...first, listed: true } }, 3)
  const newer = { ...write.value, node: { ...policy, policy_version: 3, anonymous: true } }
  const heartbeat = { ...newer, node: { ...newer.node, report: { reported_at: 45 } } }
  const saved = committed(initial, write)
  const observed = nodeObserved(saved, 'A', sample(4, newer))
  const latest = nodeObserved(observed, 'A', sample(2, heartbeat))
  assert.deepEqual(cachedNode(observed, 'A').value, newer)
  assert.deepEqual(cachedNode(latest, 'A').value, heartbeat)
  assert.deepEqual(cachedNode(nodeObserved(latest, 'A', sample(5, null)), 'A').value, heartbeat)
  assert.equal(cachedNode(nodeObserved(latest, 'A', sample(7, null)), 'A').value, null)
})

test('a confirmed enrollment survives both refresh failures until detail and list recover independently', async t => {
  const added = { node: a, directory: { ...second, listed: true } }
  const reported = { ...a, report: { reported_at: 45 } }
  const recovered = { ...second, kv_delivery: delivered }
  const before = list(1, [])
  let cache = committed(fromFleet(before), receipt(3, added, 2))

  const offline = new Error('offline')
  const failures = {}
  let online = false
  async function read(value) {
    if (!online) throw offline
    return value
  }

  const visibility = new EventTarget()
  const fleet = monitor({
    watching: false, receivedAt: before.receivedAt,
    read: () => read(list(7, [reported], recovered)),
    accept: result => { cache = fleetObserved(cache, result) },
    failed: error => { failures.list = error },
  }, visibility)
  t.after(fleet.stop)
  const detail = monitor({
    receivedAt: null,
    read: () => read(sample(6, { node: reported, directory: { ...recovered, listed: true } })),
    accept: result => { cache = nodeObserved(cache, 'A', result) },
    failed: error => { failures.detail = error },
  }, visibility)
  t.after(detail.stop)

  await Promise.all([fleet.refreshAfterWrite(), detail.refresh()])
  assert.deepEqual(failures, { list: offline, detail: offline })
  assert.deepEqual(cachedNode(cache, 'A').value, added)
  assert.deepEqual(visibleFleet(cache).snapshot.node_page.entries, [a])
  assert.equal(visibleFleet(cache).snapshot.receivedAt, before.receivedAt)
  assert.equal(cache.invalidated, true)

  online = true
  await detail.refresh()
  assert.deepEqual(cachedNode(cache, 'A').value.node, reported)
  assert.deepEqual(directoryHead(cache).kv_delivery, delivered)
  assert.equal(cache.invalidated, true)

  await fleet.refresh()
  assert.deepEqual(visibleFleet(cache).snapshot.node_page.entries, [reported])
  assert.equal(cache.invalidated, false)
})

test('removal and subsequent re-enrollment use distinct revisions', () => {
  const added = { node: { ...a, spec: { node_key: 'C' } }, directory: { ...second, listed: true } }
  const cache = committed(initial, receipt(2, added))
  assert.deepEqual(cachedNode(cache, 'C').value, added)
  assert.deepEqual(visibleFleet(cache).snapshot.node_page.entries, [a, b, added.node])
  const withdrawn = { ...second, serial: 3, digest: 'withdrawn', listed: false }
  const disabled = { node: { ...added.node, state: 'disabled', policy_version: 2 }, directory: withdrawn }
  const afterDisable = committed(cache, receipt(3, disabled))
  const removed = committed(afterDisable, receipt(5, { removed: 'C', directory: withdrawn }))
  assert.deepEqual(cachedNode(removed, 'C').value, null)
  assert.deepEqual(visibleFleet(removed).snapshot.node_page.entries, [a, b])
  assert.equal(nodeObserved(removed, 'C', sample(4, disabled)), removed)
  const missing = nodeObserved(removed, 'C', sample(6, null))
  const latePolicy = committed(missing, receipt(7, disabled, 3))
  assert.equal(cachedNode(latePolicy, 'C').value, null)
  const confirmed = fleetObserved(removed, list(6, [a, b], withdrawn))
  assert.equal(cachedNode(committed(confirmed, receipt(7, disabled)), 'C'), undefined)
  assert.equal(cachedNode(nodeObserved(confirmed, 'C', sample(4, disabled)), 'C'), undefined)
  const replacement = { ...added.node, policy_version: 3 }
  const refreshed = fleetObserved(removed, list(6, [a, b, replacement], { ...second, serial: 4, digest: 'replacement' }))
  assert.deepEqual(cachedNode(refreshed, 'C').value.node, replacement)
})

test('a newer heartbeat and recovered delivery survive a delayed write response', () => {
  const heartbeat = { ...activated.node, report: { reported_at: 45 }, report_stale: false }
  const latest = { node: heartbeat, directory: { ...activated.directory, kv_delivery: delivered } }
  const fresh = nodeObserved(initial, 'A', sample(3, latest))
  assert.deepEqual(cachedNode(committed(fresh, receipt(4, activated)), 'A').value, latest)
  const updated = fleetObserved(fresh, list(2, [activated.node, b], second))
  assert.deepEqual(visibleFleet(updated).snapshot.directory.kv_delivery, delivered)
  assert.deepEqual(cachedNode(updated, 'A').value.node, heartbeat)
  assert.equal(updated.list.receivedAt, 2000)
})

test('a delayed receipt cannot rewind delivery even with identical policy, membership and heartbeat', () => {
  const pending = receipt(5, activated, 2)
  const deliveredNode = { ...activated, directory: { ...activated.directory, kv_delivery: delivered } }
  const observed = nodeObserved(initial, 'A', sample(3, deliveredNode))
  const result = committed(observed, pending)
  assert.deepEqual(cachedNode(result, 'A').value, deliveredNode)
  assert.deepEqual(directoryHead(result).kv_delivery, delivered)
  assert.equal(nodeObserved(result, 'A', sample(4, null)), result)
  const lateList = fleetObserved(result, list(4))
  assert.deepEqual(cachedNode(lateList, 'A').value, deliveredNode)
  assert.equal(lateList.invalidated, true)
  assert.equal(cachedNode(nodeObserved(result, 'B', sample(4, null)), 'B').value, null)
})

test('a saved policy and KV delivery are ordered independently on the same head', () => {
  const policy = { ...activated.node, policy_version: 2, anonymous: false }
  const write = receipt(5, { ...activated, node: policy }, 2)
  const deliveredNode = { ...activated, directory: { ...activated.directory, kv_delivery: delivered } }
  const fresh = nodeObserved(initial, 'A', sample(3, deliveredNode))
  const result = committed(fresh, write)
  assert.deepEqual(cachedNode(result, 'A').value, { ...deliveredNode, node: policy })
  assert.equal(nodeObserved(result, 'A', sample(4, null)), result)
  const lateList = fleetObserved(result, list(4))
  assert.deepEqual(cachedNode(lateList, 'A').value, { ...deliveredNode, node: policy })
  const reversed = nodeObserved(committed(initial, write), 'A', sample(3, deliveredNode))
  assert.deepEqual(cachedNode(reversed, 'A').value, cachedNode(lateList, 'A').value)
  const unavailable = { ...deliveredNode.directory, kv_delivery: { state: 'unavailable' } }
  const outage = nodeObserved(result, 'A', sample(6, { node: policy, directory: unavailable }))
  assert.deepEqual(cachedNode(outage, 'A').value.directory, unavailable)
})

test('a cached node disappearing invalidates the list, an unknown direct URL does not', () => {
  assert.equal(nodeObserved(initial, 'B', sample(2, null)).invalidated, true)
  assert.equal(nodeObserved(initial, 'C', sample(2, null)).invalidated, false)
})

test('delivery recovery is shared only by nodes on the same directory revision', () => {
  const unavailable = { node: a, directory: { ...first, listed: true, kv_delivery: { state: 'unavailable' } } }
  const warning = nodeObserved(initial, 'A', sample(2, unavailable))
  assert.equal(cachedNode(warning, 'B').value.directory.kv_delivery.state, 'unavailable')
  const recovered = nodeObserved(warning, 'B', sample(3, { node: b, directory: { ...first, listed: true } }))
  assert.deepEqual(cachedNode(recovered, 'A').value.directory.kv_delivery, delivered)
  const changed = committed(recovered, receipt(4, activated))
  assert.deepEqual(cachedNode(changed, 'B').value.directory.kv_delivery, delivered)
  assert.equal(cachedNode(changed, 'A').value.directory.kv_delivery.state, 'pending')
})

test('direct node reads leave partial page coverage intact', () => {
  const partial = list(1)
  partial.node_page.next_cursor = 'B'
  const outside = { node: { ...a, spec: { node_key: 'C' } }, directory: { ...first, listed: true } }
  const observed = nodeObserved(fromFleet(partial), 'C', sample(2, outside))
  assert.deepEqual(visibleFleet(observed).snapshot.node_page, partial.node_page)
  assert.deepEqual(cachedNode(observed, 'C').value, outside)
})

test('overlapping lists keep newer rows without replacing the more recent overview or reviving removed nodes', () => {
  const disabled = { ...a, spec: { node_key: 'C' }, state: 'disabled' }
  const policy = { ...a, anonymous: false, policy_version: 2 }
  const heartbeat = { ...b, report: { reported_at: 45 } }
  const before = fromFleet(list(1, [a, b, disabled]))
  const advanced = list(2, [policy, b])
  const later = list(3, [a, heartbeat, disabled])
  for (const cache of [
    fleetObserved(fleetObserved(before, advanced), later),
    fleetObserved(fleetObserved(before, later), advanced),
  ]) {
    assert.equal(cache.list.receivedAt, later.receivedAt)
    assert.deepEqual(visibleFleet(cache).snapshot.node_page.entries, [policy, heartbeat])
    assert.deepEqual(cachedNode(cache, 'A').value.node, policy)
    assert.ok(!cachedNode(cache, 'C')?.value)
  }
})

test('an enrollment survives a delayed list and stays available outside a refreshed partial range', () => {
  const added = { node: { ...a, spec: { node_key: 'C' } }, directory: activated.directory }
  const enrolled = committed(initial, receipt(5, added, 2))
  const older = fleetObserved(enrolled, list(3))
  assert.deepEqual(cachedNode(older, 'C').value, added)
  assert.equal(older.invalidated, true)
  const page = list(6, [a, b], second)
  page.directory.keys.push('C')
  page.node_page.next_cursor = 'B'
  const partial = fleetObserved(older, page)
  assert.deepEqual(cachedNode(partial, 'C').value, added)
  assert.equal(partial.invalidated, false)
  assert.deepEqual(visibleFleet(partial).snapshot.node_page, page.node_page)
  const advancedPage = { ...page, order: 7, directory: { ...page.directory, serial: 3, digest: 'third' } }
  const outside = fleetObserved(partial, advancedPage)
  assert.equal(outside.invalidated, false)
  assert.deepEqual(cachedNode(outside, 'C').value, added)
  assert.equal(directoryHead(outside).digest, advancedPage.directory.digest)
  const next = { entries: [added.node], next_cursor: null }
  assert.equal(pageObserved(outside, page.order, next), outside)
  const complete = pageObserved(outside, advancedPage.order, next)
  assert.equal(complete.changes.size, 0)
  assert.equal(cachedNode(complete, 'C').value.directory.serial, advancedPage.directory.serial)
  assert.equal(complete.list.nodePages, 2)
})
