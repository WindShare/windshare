import type { Delivery, DirectoryRevision, FleetSnapshot, NodePage, NodeReading, NodeReceipt } from '../model'

interface DeliveryReading {
  observation: number
  delivery: Delivery
}

export interface FleetCache {
  list: FleetSnapshot
  // A detail can prove a newer head without certifying other rows or expiry.
  head: DirectoryRevision
  changes: ReadonlyMap<string, NodeReading>
  delivery: ReadonlyMap<string, DeliveryReading>
  invalidated: boolean
}

export function fromFleet(list: FleetSnapshot): FleetCache {
  const { directory: head, observation } = list
  const delivery = new Map([[head.digest, { observation, delivery: head.kv_delivery }]])
  return { list, head, delivery, changes: new Map(), invalidated: false }
}

function compareDirectory(a: DirectoryRevision, b: DirectoryRevision) {
  return a.generation - b.generation || a.serial - b.serial
}

// A second command can leave the signed head unchanged. Keep the first
// receipt for a revision so delayed replies and no-ops cannot renew its checks.
export function managedDirectory(current: DirectoryRevision | undefined, receipt: NodeReceipt) {
  const { directory } = receipt.value
  return current && compareDirectory(current, directory) >= 0 ? current : directory
}

// Delivery can fail again after a successful write (for example, during
// drift repair). Only the authority's observation orders readings of one digest.
function observeDirectory(cache: FleetCache, revision: DirectoryRevision, observation: number): FleetCache {
  const { digest, kv_delivery } = revision
  const prior = cache.delivery.get(digest)
  if (prior && prior.observation >= observation) return cache
  const delivery = new Map(cache.delivery).set(digest, { observation, delivery: kv_delivery })
  const head = compareDirectory(revision, cache.head) >= 0 ? revision : cache.head
  return { ...cache, delivery, head, invalidated: cache.invalidated || head.digest !== cache.list.directory.digest }
}

function withDelivery<T extends DirectoryRevision>(cache: FleetCache, directory: T): T {
  const latest = cache.delivery.get(directory.digest)
  return latest ? { ...directory, kv_delivery: latest.delivery } : directory
}

export function directoryHead(cache: FleetCache): DirectoryRevision {
  return cache.head
}

function fromList(list: FleetSnapshot, id: string): NodeReading | undefined {
  const node = list.node_page.entries.find(entry => entry.spec.node_key === id)
  const { receivedAt, observation } = list
  if (!node) return list.node_page.next_cursor ? undefined : { value: null, receivedAt, observation }
  const { generation, serial, digest, kv_delivery, keys } = list.directory
  const directory = { generation, serial, digest, kv_delivery, listed: keys.includes(id) }
  return { value: { node, directory }, receivedAt, observation }
}

export function cachedNode(cache: FleetCache, id: string): NodeReading | undefined {
  const sample = cache.changes.get(id) ?? fromList(cache.list, id)
  if (!sample?.value) return sample
  const { node, directory } = sample.value
  return { ...sample, value: { node, directory: withDelivery(cache, directory) } }
}

// State, applied policy, heartbeat and cutoff readiness are evaluated together
// in one transaction. Combining fields from two responses can invent a node
// that never existed, even when the policy version and heartbeat time match.
function observeNode(cache: FleetCache, id: string, reading: NodeReading): FleetCache {
  const current = cache.changes.get(id) ?? fromList(cache.list, id)
  if (current && current.observation >= reading.observation) return cache
  const changes = new Map(cache.changes).set(id, reading)
  const missing = reading.value === null && !!current?.value
  return { ...cache, changes, invalidated: cache.invalidated || missing }
}

export function nodeObserved(cache: FleetCache, id: string, reading: NodeReading): FleetCache {
  const next = reading.value ? observeDirectory(cache, reading.value.directory, reading.observation) : cache
  return observeNode(next, id, reading)
}

export function committed(cache: FleetCache, receipt: NodeReceipt): FleetCache {
  const { value, observation, receivedAt } = receipt
  const next = observeDirectory(cache, value.directory, observation)
  if ('removed' in value) return observeNode(next, value.removed, { value: null, observation, receivedAt })
  return observeNode(next, value.node.spec.node_key, { value, observation, receivedAt })
}

export function fleetObserved(cache: FleetCache, incoming: FleetSnapshot): FleetCache {
  if (incoming.observation <= cache.list.observation) return cache
  return replaceRange(observeDirectory(cache, incoming.directory, incoming.observation), incoming)
}

// A cursor only extends the range that issued it. A late page cannot certify
// a newer overview or displace a more recent detail on its own.
export function pageObserved(cache: FleetCache, observation: number, page: NodePage): FleetCache {
  const { list } = cache
  if (list.observation !== observation || cache.invalidated || !list.node_page.next_cursor) return cache
  const entries = [...list.node_page.entries, ...page.entries]
  return replaceRange(cache, { ...list, nodePages: list.nodePages + 1, node_page: { ...page, entries } })
}

function replaceRange(cache: FleetCache, list: FleetSnapshot): FleetCache {
  const covered = new Set(list.node_page.entries.map(node => node.spec.node_key))
  const changes = new Map<string, NodeReading>()
  const digests = new Set([list.directory.digest, cache.head.digest])
  let invalidated = cache.head.digest !== list.directory.digest
  for (const [id, reading] of cache.changes) {
    // A partial range cannot prove an off-page node's absence.
    if (list.observation >= reading.observation && (covered.has(id) || !list.node_page.next_cursor)) continue
    changes.set(id, reading)
    if (reading.value) digests.add(reading.value.directory.digest)
    else if (covered.has(id)) invalidated = true
  }
  const delivery = new Map([...cache.delivery].filter(([digest]) => digests.has(digest)))
  return { list, head: cache.head, changes, delivery, invalidated }
}

// Only rows backed by a newer observation change. Keep the overview's own
// timestamp and directory version until a complete range has been sampled.
export function visibleFleet(cache: FleetCache) {
  const { list, changes } = cache
  const entries = new Map(list.node_page.entries.map(node => [node.spec.node_key, node]))
  const listed = new Set(list.directory.keys)
  for (const [id, { value }] of changes) {
    if (list.node_page.next_cursor && !entries.has(id)) continue
    if (value) entries.set(id, value.node)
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
