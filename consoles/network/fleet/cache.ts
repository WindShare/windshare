import type { Delivery, DirectoryRevision, FleetSnapshot, NodeCommit, NodeDetails, NodePage, NodeReceipt, NodeSnapshot } from '../model'

export interface Observation {
  value: NodeSnapshot | null
  receivedAt: number
  order: number
}

interface CachedSample {
  value: NodeCommit | null
  receivedAt: number
  order: number
  // A not-found response has no directory or policy version. Only a read
  // started after this node's last confirmation can establish its absence.
  ignoreMissingThrough: number
}

interface DeliveryReading {
  order: number
  delivery: Delivery
}

export interface FleetCache {
  list: FleetSnapshot
  // A detail observation belongs to one node. It cannot certify the rest of the list.
  changes: ReadonlyMap<string, CachedSample>
  delivery: ReadonlyMap<string, DeliveryReading>
  invalidated: boolean
}

export function fromFleet(list: FleetSnapshot): FleetCache {
  const { digest, kv_delivery } = list.directory
  const delivery = new Map([[digest, { order: list.order, delivery: kv_delivery }]])
  return { list, delivery, changes: new Map(), invalidated: false }
}

function fromList(list: FleetSnapshot, id: string): CachedSample | undefined {
  const node = list.node_page.entries.find(entry => entry.spec.node_key === id)
  if (!node) return
  const { generation, serial, digest, kv_delivery, keys } = list.directory
  const directory = { generation, serial, digest, kv_delivery, listed: keys.includes(id) }
  return { value: { node, directory }, receivedAt: list.receivedAt, order: list.order, ignoreMissingThrough: list.order }
}

// A node's policy and a directory's delivery can advance independently.
// A receipt may confirm a newer policy but predate a different node's KV read.
function observeDelivery(cache: FleetCache, revision: DirectoryRevision, order: number): FleetCache {
  const { digest, kv_delivery } = revision
  const prior = cache.delivery.get(digest)
  if (prior && prior.order >= order) return cache
  const delivery = new Map(cache.delivery).set(digest, { order, delivery: kv_delivery })
  return { ...cache, delivery }
}

function withDelivery<T extends DirectoryRevision>(cache: FleetCache, directory: T): T {
  const latest = cache.delivery.get(directory.digest)
  return latest ? { ...directory, kv_delivery: latest.delivery } : directory
}

function observation(cache: FleetCache, id: string) {
  return cache.changes.get(id) ?? fromList(cache.list, id)
}

export function cachedNode(cache: FleetCache, id: string) {
  const sample = observation(cache, id)
  if (!sample) return
  if (!sample.value || 'removed' in sample.value) return { ...sample, value: null }
  const { node, directory } = sample.value
  return { ...sample, value: { node, directory: withDelivery(cache, directory) } }
}

function compareDirectory(a: DirectoryRevision, b: DirectoryRevision) {
  return a.generation - b.generation || a.serial - b.serial
}

// A node can prove a newer signed head before the next list supplies its
// membership and expiry. Only the KV reading for that same digest applies.
export function directoryHead(cache: FleetCache): DirectoryRevision {
  let head: DirectoryRevision = cache.list.directory
  for (const { value } of cache.changes.values()) {
    if (value && compareDirectory(value.directory, head) > 0) head = value.directory
  }
  return withDelivery(cache, head)
}

function compareNode(a: NodeDetails, b: NodeDetails) {
  return a.policy_version - b.policy_version
    || (a.report?.reported_at ?? 0) - (b.report?.reported_at ?? 0)
}

// Activation can leave policy unchanged, and a policy edit need not publish
// a directory. Dispatch order only breaks ties between equivalent observations.
function compare(a: CachedSample, b: CachedSample) {
  if (!a.value || !b.value) return a.ignoreMissingThrough - b.ignoreMissingThrough
  const revision = compareDirectory(a.value.directory, b.value.directory)
  if (revision) return revision
  // Removing a disabled node leaves the signed head unchanged. Re-enrollment
  // always publishes a new one.
  if ('removed' in a.value) return 'removed' in b.value ? a.order - b.order : 1
  if ('removed' in b.value) return -1
  return compareNode(a.value.node, b.value.node) || a.order - b.order
}

function reconcile(current: CachedSample, incoming: CachedSample): CachedSample {
  const latest = compare(incoming, current) > 0 ? incoming : current
  // A delayed acknowledgement still rules out earlier unversioned misses,
  // even when a newer snapshot already supplies the visible node.
  const ignoreMissingThrough = Math.max(current.ignoreMissingThrough, incoming.ignoreMissingThrough)
  return latest.ignoreMissingThrough === ignoreMissingThrough ? latest : { ...latest, ignoreMissingThrough }
}

function acrossRefresh(sample: CachedSample, list: FleetSnapshot, id: string) {
  const row = fromList(list, id)
  if (row) {
    const selected = reconcile(sample, row)
    return selected === row ? undefined : selected
  }
  // A partial range cannot prove removal. A complete one can retire the
  // receipt only when its directory has caught up with the node.
  if (list.node_page.next_cursor) return sample
  if (!sample.value) return sample.order > list.order ? sample : undefined
  return compareDirectory(sample.value.directory, list.directory) > 0 ? sample : undefined
}

// Console reloads and fleet polls can overlap. On one signed head the
// newer request owns the range and overview, but either can prove a newer
// policy, heartbeat, or the removal of an already disabled node.
function reconcileLists(current: FleetSnapshot, incoming: FleetSnapshot): FleetSnapshot {
  const revision = compareDirectory(incoming.directory, current.directory)
  if (revision !== 0) return revision > 0 ? incoming : current
  if (incoming.order === current.order) return current
  const [base, other] = incoming.order > current.order ? [incoming, current] : [current, incoming]
  const rows = new Map(other.node_page.entries.map(node => [node.spec.node_key, node]))
  const entries = base.node_page.entries.flatMap(node => {
    const prior = rows.get(node.spec.node_key)
    if (!prior && !other.node_page.next_cursor && node.state === 'disabled') return []
    return prior && compareNode(prior, node) > 0 ? prior : node
  })
  return { ...base, node_page: { ...base.node_page, entries } }
}

export function fleetObserved(cache: FleetCache, incoming: FleetSnapshot): FleetCache {
  const list = reconcileLists(cache.list, incoming)
  return list === cache.list ? cache : replaceRange(cache, list)
}

// A cursor only extends the range that issued it. Newly covered rows must
// reconcile with direct reads and receipts just like the first page.
export function pageObserved(cache: FleetCache, order: number, page: NodePage): FleetCache {
  const { list } = cache
  if (list.order !== order || cache.invalidated || !list.node_page.next_cursor) return cache
  const entries = [...list.node_page.entries, ...page.entries]
  return replaceRange(cache, { ...list, nodePages: list.nodePages + 1, node_page: { ...page, entries } })
}

function replaceRange(cache: FleetCache, list: FleetSnapshot): FleetCache {
  let next = fromFleet(list)
  for (const [id, sample] of cache.changes) {
    const retained = acrossRefresh(sample, list, id)
    if (retained) next = retain(next, id, retained)
  }
  // A list only reads delivery for its own digest. Keep the independent
  // reading for every other directory still displayed by a retained node.
  const delivery = new Map(next.delivery)
  const prior = cache.delivery.get(list.directory.digest)
  if (prior && prior.order > list.order) delivery.set(list.directory.digest, prior)
  for (const { value } of next.changes.values()) {
    if (!value || delivery.has(value.directory.digest)) continue
    const reading = cache.delivery.get(value.directory.digest)
    if (reading) delivery.set(value.directory.digest, reading)
  }
  return { ...next, delivery }
}

function retain(cache: FleetCache, id: string, sample: CachedSample): FleetCache {
  const { list } = cache
  const { value } = sample
  const changed = value && 'node' in value
    ? compareDirectory(value.directory, list.directory) > 0
    : !!fromList(list, id)
  return {
    ...cache,
    changes: new Map(cache.changes).set(id, sample),
    invalidated: cache.invalidated || changed,
  }
}

function supersededByList(list: FleetSnapshot, id: string, directory: DirectoryRevision) {
  if (list.node_page.next_cursor) return false
  const revision = compareDirectory(list.directory, directory)
  return revision > 0 || (revision === 0 && !fromList(list, id))
}

function observe(cache: FleetCache, id: string, sample: Observation | NodeReceipt): FleetCache {
  const { value, order, receivedAt } = sample
  const current = observation(cache, id)
  const ignoreMissingThrough = 'confirmedOrder' in sample ? sample.confirmedOrder : order
  const incoming = { value, order, receivedAt, ignoreMissingThrough }
  // A complete list can still rule out a delayed receipt after a removal
  // has been retired. A bare not-found response cannot replace that proof.
  if (!current?.value && value && supersededByList(cache.list, id, value.directory)) return cache
  if (!value && current?.value && 'removed' in current.value) return cache
  if (!value && !current && order <= cache.list.order) return cache
  const selected = current ? reconcile(current, incoming) : incoming
  // A losing write can confirm the operation but cannot refresh its stale
  // delivery status. Reads of the same digest remain independent of policy.
  const staleWrite = 'confirmedOrder' in sample && selected.order !== order
  const next = !staleWrite && value && value.directory.digest === selected.value?.directory.digest
    ? observeDelivery(cache, value.directory, order) : cache
  return selected === current ? next : retain(next, id, selected)
}

export function nodeObserved(cache: FleetCache, id: string, sample: Observation): FleetCache {
  return observe(cache, id, sample)
}

export function committed(cache: FleetCache, command: NodeReceipt): FleetCache {
  const { value } = command
  const id = 'removed' in value ? value.removed : value.node.spec.node_key
  return observe(cache, id, command)
}

// Only rows backed by a newer observation change. Keep the overview's own
// timestamp and directory version until a complete range has been sampled.
export function visibleFleet(cache: FleetCache) {
  const { list, changes } = cache
  const entries = new Map(list.node_page.entries.map(node => [node.spec.node_key, node]))
  const listed = new Set(list.directory.keys)
  for (const [id, { value }] of changes) {
    if (list.node_page.next_cursor && !entries.has(id)) continue
    if (value && 'node' in value) entries.set(id, value.node)
    else entries.delete(id)
    if (value?.directory.listed) listed.add(id)
    else listed.delete(id)
  }
  return {
    snapshot: { ...list, directory: withDelivery(cache, list.directory),
      node_page: { ...list.node_page, entries: [...entries.values()] } },
    listed: [...listed],
    directoryFor: (id: string) => withDelivery(cache, changes.get(id)?.value?.directory ?? list.directory),
  }
}
