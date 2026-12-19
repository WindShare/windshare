import type { Delivery, DirectoryRevision, FleetSnapshot, NodeSnapshot, NodeReceipt } from '../model'

export interface Observation {
  value: NodeSnapshot | null
  receivedAt: number
  order: number
}

type Sample = Observation | NodeReceipt
// A late acknowledgement can fence earlier reads without replacing the
// fresher observation the operator is already looking at.
type CachedSample = Sample & { through: number }

interface DeliveryReading {
  order: number
  delivery: Delivery
}

export interface FleetCache {
  list: FleetSnapshot
  // A detail observation belongs to one node. It cannot certify the rest of the list.
  changes: ReadonlyMap<string, CachedSample>
  delivery: ReadonlyMap<string, DeliveryReading>
  committedThrough: number
  invalidated: boolean
}

export function fromFleet(list: FleetSnapshot): FleetCache {
  const { digest, kv_delivery } = list.directory
  const delivery = new Map([[digest, { order: list.order, delivery: kv_delivery }]])
  return { list, delivery, changes: new Map(), committedThrough: 0, invalidated: false }
}

function fromList(list: FleetSnapshot, id: string): CachedSample | undefined {
  const node = list.node_page.entries.find(entry => entry.spec.node_key === id)
  if (!node) return
  const { generation, serial, digest, kv_delivery, keys } = list.directory
  const directory = { generation, serial, digest, kv_delivery, listed: keys.includes(id) }
  return { value: { node, directory }, receivedAt: list.receivedAt, order: list.order, through: list.order }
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

// Changing canary to active need not change admission. Conversely, a policy
// change need not republish the directory. No one counter orders both.
function compare(a: Sample, b: Sample) {
  if (!a.value || !b.value) return a.order - b.order
  const revision = compareDirectory(a.value.directory, b.value.directory)
  if (revision) return revision
  // Removal of an already disabled node does not advance the signed head.
  // Re-enrollment always publishes a new one.
  if ('removed' in a.value) return 'removed' in b.value ? a.order - b.order : 1
  if ('removed' in b.value) return -1
  const left = a.value.node
  const right = b.value.node
  return left.policy_version - right.policy_version
    || (left.report?.reported_at ?? 0) - (right.report?.reported_at ?? 0)
    || a.order - b.order
}

export function fleetObserved(cache: FleetCache, list: FleetSnapshot): FleetCache {
  if (list.order <= Math.max(cache.list.order, cache.committedThrough)) return cache
  if (compareDirectory(list.directory, cache.list.directory) < 0) return cache
  let next = fromFleet(list)
  for (const [id, sample] of cache.changes) {
    const incoming = fromList(list, id)
    if (incoming ? compare(sample, incoming) > 0 : sample.order > list.order) next = retain(next, id, sample)
  }
  const delivery = new Map(next.delivery)
  for (const [digest, reading] of cache.delivery) {
    if (reading.order > list.order) delivery.set(digest, reading)
  }
  return { ...next, delivery }
}

function retain(cache: FleetCache, id: string, sample: CachedSample): FleetCache {
  const { list } = cache
  const { value } = sample
  const changed = value && 'node' in value
    ? value.directory.digest !== list.directory.digest
    : !!fromList(list, id)
  return {
    ...cache,
    changes: new Map(cache.changes).set(id, sample),
    invalidated: cache.invalidated || changed,
  }
}

export function nodeObserved(cache: FleetCache, id: string, sample: Observation): FleetCache {
  const current = observation(cache, id)
  if (sample.order <= (current?.through ?? cache.list.order)) return cache
  if (current && compare(sample, current) <= 0) return cache
  const next = sample.value ? observeDelivery(cache, sample.value.directory, sample.order) : cache
  return retain(next, id, { ...sample, through: sample.order })
}

export function committed(cache: FleetCache, command: NodeReceipt): FleetCache {
  const { value: receipt, confirmedOrder } = command
  const id = 'removed' in receipt ? receipt.removed : receipt.node.spec.node_key
  const current = observation(cache, id)
  const revision = compareDirectory(receipt.directory, current?.value?.directory ?? cache.list.directory)
  if (revision < 0) return cache
  // A complete list already proves absence at this revision, even after the
  // explicit removal receipt has been retired by a successful list refresh.
  if (!current && !cache.list.node_page.next_cursor && revision === 0 && 'node' in receipt) return cache
  const acknowledged = { ...cache, committedThrough: Math.max(cache.committedThrough, confirmedOrder) }
  const through = Math.max(current?.through ?? 0, confirmedOrder)
  if (current && compare(command, current) <= 0) return retain(acknowledged, id, { ...current, through })
  const next = observeDelivery(acknowledged, receipt.directory, command.order)
  return retain(next, id, { ...command, through })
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
