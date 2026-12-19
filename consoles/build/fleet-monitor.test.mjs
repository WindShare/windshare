import assert from 'node:assert/strict'
import test from 'node:test'
import { managedDirectory } from '../network/fleet/cache.ts'
import { deliveryChecks } from '../network/fleet/delivery-checks.ts'
import { monitor } from '../network/fleet/monitor.ts'
import { readFleet } from '../network/fleet/read.ts'

const minute = 60_000

test.beforeEach(t => t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: minute }))

function observe(t, read, age = 0, watching = true) {
  const visibility = new EventTarget()
  const values = []
  const errors = []
  const { stop, refresh, refreshAfterWrite, recheck, watch } = monitor({
    watching,
    receivedAt: age === null ? null : Date.now() - age, read,
    accept: value => values.push(value),
    failed: reason => errors.push(reason),
  }, visibility)
  t.after(stop)
  return {
    values, errors, stop, refresh, refreshAfterWrite, recheck, watch, visibility,
    async tick(ms) {
      t.mock.timers.tick(ms)
      // Settle both the read and its scheduling callback before moving the clock.
      await new Promise(resolve => setImmediate(resolve))
    },
    hide(hidden) {
      visibility.hidden = hidden
      visibility.dispatchEvent(new Event('visibilitychange'))
    },
  }
}

test('reads are serialized, visibility cancels pending work and resuming refreshes immediately', async t => {
  const requests = []
  const watch = observe(t, signal => {
    const pending = Promise.withResolvers()
    requests.push({ ...pending, signal })
    return pending.promise
  }, minute / 2)
  await watch.tick(minute / 2 - 1)
  assert.equal(requests.length, 0)
  await watch.tick(1)
  await watch.tick(3 * minute)
  const joined = watch.refresh()
  assert.equal(requests.length, 1)
  watch.hide(true)
  assert(requests[0].signal.aborted)
  await watch.tick(10 * minute)
  assert.equal(requests.length, 1)
  watch.hide(false)
  assert.equal(requests.length, 2)
  requests[0].resolve('obsolete')
  requests[1].resolve('current')
  await joined
  assert.deepEqual(watch.values, ['current'])
  await watch.tick(minute)
  watch.stop()
  assert(requests[2].signal.aborted)
  requests[2].reject(new Error('cancelled'))
  watch.hide(false)
  await watch.tick(10 * minute)
  assert.deepEqual(watch.errors, [])
  assert.equal(requests.length, 3)
})

test('failures back off to five minutes and a success restores the normal cadence', async t => {
  let reads = 0
  const watch = observe(t, async () => {
    if (++reads <= 4) throw new Error('offline')
    return reads
  })
  for (const delay of [1, 2, 4, 5, 5, 1]) {
    const before = reads
    await watch.tick(delay * minute - 1)
    assert.equal(reads, before)
    await watch.tick(1)
    assert.equal(reads, before + 1)
  }
  assert.equal(watch.errors.length, 4)
  assert.deepEqual(watch.values, [5, 6])
})

test('a manual read replaces the pending timer and is shared with another caller', async t => {
  const watch = observe(t, async () => Date.now())
  await watch.tick(minute / 2)
  const first = watch.refresh()
  assert.equal(watch.refresh(), first)
  await first
  await watch.tick(minute - 1)
  assert.equal(watch.values.length, 1)
  await watch.tick(1)
  assert.equal(watch.values.length, 2)
})

test('an invalidated sample refreshes immediately and a committed write supersedes that read', async t => {
  const pending = Promise.withResolvers()
  let initial
  const watch = observe(t, signal => {
    if (initial) return Promise.resolve('after write')
    initial = signal
    return pending.promise
  }, null)
  await watch.tick(0)
  assert.ok(initial)
  await watch.refreshAfterWrite()
  assert.ok(initial.aborted)
  pending.resolve('before write')
  await watch.tick(0)
  assert.deepEqual(watch.values, ['after write'])
  assert.deepEqual(watch.errors, [])
})

test('extra reads retain the regular deadline and join a manual or scheduled read in either order', async t => {
  const pending = Promise.withResolvers()
  let reads = 0
  const list = observe(t, async () => ++reads === 2 ? pending.promise : reads)
  await list.tick(3000)
  assert.equal(await list.recheck(), 1)
  await list.tick(minute - 3001)
  assert.equal(reads, 1)
  const extra = list.recheck()
  await list.tick(1)
  assert.equal(reads, 2)
  assert.equal(list.refresh(), extra)
  pending.resolve(2)
  await extra
  await list.tick(minute - 1)
  assert.equal(reads, 2)
  const manual = list.refresh()
  assert.equal(list.recheck(), manual)
  await manual
  await list.tick(minute)
  assert.deepEqual(list.values, [1, 2, 3, 4])
})

test('a failed extra observation reports the outage without moving the next poll or doubling its backoff', async t => {
  const list = observe(t, async () => { throw new Error('offline') })
  await list.tick(3000)
  assert.equal(await list.recheck(), undefined)
  await list.tick(minute - 3000)
  assert.equal(list.errors.length, 2)
  await list.tick(2 * minute)
  assert.equal(list.errors.length, 3)
})

test('refresh follows new page boundaries only as far as the operator loaded', async () => {
  const cursors = []
  const api = {
    fleet: async () => ({ observation: 7, directory: {}, activity: { accounts_created: 2 }, account_count: 21, entries: ['A'], next_cursor: 'A' }),
    nodes: async after => {
      cursors.push(after)
      return { entries: ['B'], next_cursor: 'B' }
    },
  }
  const signal = new AbortController().signal
  const first = await readFleet(api, 1, signal)
  assert.deepEqual(first.node_page, { entries: ['A'], next_cursor: 'A' })
  const both = await readFleet(api, 2, signal)
  assert.deepEqual(cursors, ['A'])
  assert.deepEqual(both.node_page, { entries: ['A', 'B'], next_cursor: 'B' })
  assert.equal(both.observation, 7)
  assert.equal(both.account_count, 21)
  assert.equal(both.activity.accounts_created, 2)
  api.nodes = async () => { throw new Error('page unavailable') }
  await assert.rejects(readFleet(api, 2, signal), /page unavailable/)
  api.fleet = async () => ({ entries: ['A'], next_cursor: null })
  const shrunk = await readFleet(api, 2, signal)
  assert.equal(shrunk.nodePages, 1)
})

test('post-write list refresh survives navigation and joins a manual refresh without starting hidden polling', async t => {
  const pending = Promise.withResolvers()
  let reads = 0
  const list = observe(t, () => {
    reads++
    return pending.promise
  }, null, false)
  await list.tick(2 * minute)
  assert.equal(reads, 0)
  const after = list.refreshAfterWrite()
  list.watch(true, null)
  await list.tick(0)
  assert.equal(list.refresh(), after)
  list.watch(false, null)
  pending.resolve('committed')
  await after
  await list.tick(3 * minute)
  assert.equal(reads, 1)
  assert.deepEqual(list.values, ['committed'])
})

test('hidden tabs defer a committed change until visible, then list and detail settle independently', async t => {
  const list = observe(t, async () => { throw new Error('offline') }, 0, false)
  const detail = observe(t, async () => 'current')
  list.hide(true)
  await list.refreshAfterWrite()
  await list.tick(minute)
  assert.equal(list.errors.length, 0)
  list.hide(false)
  await detail.refreshAfterWrite()
  await list.tick(0)
  assert.equal(list.errors.length, 1)
  assert.equal(detail.values.at(-1), 'current')
})

const pendingHead = { generation: 1, serial: 1, digest: 'one', kv_delivery: { state: 'pending' } }
const successor = { ...pendingHead, serial: 2, digest: 'two' }
const receipt = (observation, directory = pendingHead) => ({ observation, value: { directory: { ...directory } } })

function followDelivery(t, list) {
  const checks = deliveryChecks(list.visibility)
  t.after(checks.stop)
  checks.observe(pendingHead, list.recheck)
  let lastManaged
  return {
    ...checks,
    committed(command) {
      const next = managedDirectory(lastManaged, command)
      if (next !== lastManaged) checks.start(next)
      lastManaged = next
    },
  }
}

test('only a local commit starts two checks shared across detail and list, with no reset on another receipt for the same head', async t => {
  const list = observe(t, async () => pendingHead)
  const detail = observe(t, async () => pendingHead)
  const checks = followDelivery(t, list)
  await list.tick(15_000)
  assert.equal(list.values.length, 0)
  checks.committed(receipt(1))
  await list.refreshAfterWrite()
  await list.tick(2999)
  checks.observe(pendingHead, detail.recheck)
  assert.deepEqual(list.values, [pendingHead])
  await list.tick(1)
  assert.deepEqual(detail.values, [pendingHead])
  checks.committed(receipt(2))
  checks.observe(pendingHead, list.recheck)
  await list.tick(9999)
  assert.equal(list.values.length, 1)
  await list.tick(1)
  assert.equal(list.values.length, 2)
  checks.committed(receipt(3))
  await list.tick(15_000)
  assert.equal(list.values.length, 2)
  assert.equal(detail.values.length, 1)
})

test('the second delay begins when a slow first check confirms the target is still pending', async t => {
  const first = Promise.withResolvers()
  let reads = 0
  const list = observe(t, () => ++reads === 1 ? first.promise : Promise.resolve(pendingHead))
  const checks = followDelivery(t, list)
  checks.committed(receipt(1))
  await list.tick(3000)
  await list.tick(12_000)
  assert.equal(reads, 1)
  first.resolve(pendingHead)
  await list.tick(0)
  await list.tick(9999)
  assert.equal(reads, 1)
  await list.tick(1)
  assert.equal(reads, 2)
})

test('a different head or a non-pending observation ends checks, even before the first timer fires', async t => {
  const list = observe(t, async () => pendingHead)
  const outcomes = ['delivered', 'failed', 'unavailable'].map(state => ({ ...pendingHead, kv_delivery: { state } }))
  for (const head of [...outcomes, successor]) {
    const checks = followDelivery(t, list)
    checks.committed(receipt(1))
    checks.observe(head, list.recheck)
    checks.observe(pendingHead, list.recheck)
  }
  for (const head of outcomes) followDelivery(t, list).committed(receipt(1, head))
  await list.tick(15_000)
  assert.deepEqual(list.values, [])
})

test('only a successful pending reading for the same digest earns the second check', async t => {
  for (const result of [undefined, successor, { ...pendingHead, kv_delivery: { state: 'delivered' } }]) {
    const list = observe(t, async () => result)
    const checks = followDelivery(t, list)
    checks.committed(receipt(1))
    await list.tick(3000)
    await list.tick(10_000)
    assert.deepEqual(list.values, [result])
    list.stop()
  }
})

test('leaving the fleet or hiding the tab permanently cancels the window while normal resume still runs', async t => {
  const list = observe(t, async () => successor)
  const checks = followDelivery(t, list)
  checks.committed(receipt(1))
  checks.observe(pendingHead, undefined)
  checks.observe(pendingHead, list.recheck)
  await list.tick(3000)
  assert.equal(list.values.length, 0)
  checks.committed(receipt(2, successor))
  checks.observe(successor, list.recheck)
  await list.tick(3000)
  assert.deepEqual(list.values, [successor])
  list.hide(true)
  list.hide(false)
  await list.tick(0)
  assert.deepEqual(list.values, [successor, successor])
  await list.tick(10_000)
  assert.equal(list.values.length, 2)
})

test('a superseded in-flight result and a late receipt cannot spend or renew the new budget', async t => {
  const old = Promise.withResolvers()
  const list = observe(t, () => old.promise)
  const detail = observe(t, async () => successor)
  const checks = followDelivery(t, list)
  checks.committed(receipt(1))
  await list.tick(3000)
  checks.committed(receipt(3, successor))
  checks.observe(successor, detail.recheck)
  checks.committed(receipt(2))
  old.resolve(pendingHead)
  await list.tick(0)
  await list.tick(3000)
  assert.equal(detail.values.length, 1)
  await list.tick(10_000)
  assert.equal(detail.values.length, 2)
  await list.tick(10_000)
  assert.equal(detail.values.length, 2)
})
