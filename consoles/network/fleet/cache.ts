import type { NodeDetails, NodeSnapshot, ReceivedSnapshot } from '../model'

export function cachedNode(fleet: ReceivedSnapshot, id: string): NodeSnapshot | undefined {
  if (fleet.fleetInvalidated) return
  const node = fleet.node_page.entries.find(entry => entry.spec.node_key === id)
  if (!node) return
  const { generation, serial, digest, kv_delivery, keys } = fleet.directory
  return { node, directory: { generation, serial, digest, kv_delivery, listed: keys.includes(id) } }
}

// A policy receipt has no directory or observation time. At equal versions the
// current heartbeat may already be newer than the one returned by the write.
export function applyPolicy(current: NodeDetails, receipt?: NodeDetails): NodeDetails {
  return receipt && current.spec.node_key === receipt.spec.node_key && receipt.version > current.version
    ? receipt : current
}

export function policySaved(fleet: ReceivedSnapshot, receipt: NodeDetails): ReceivedSnapshot {
  const entries = fleet.node_page.entries.map(node => applyPolicy(node, receipt))
  return { ...fleet, node_page: { ...fleet.node_page, entries } }
}

export function nodeObserved(fleet: ReceivedSnapshot, id: string, observation: NodeSnapshot | null): ReceivedSnapshot {
  const page = fleet.node_page
  if (!observation) {
    const removed = page.entries.some(entry => entry.spec.node_key === id)
    return removed ? { ...fleet, fleetInvalidated: true } : fleet
  }
  const { node, directory } = observation
  // A different head can change any entry. Keep the old list internally
  // consistent until it is visible and can be sampled as a whole.
  if (directory.digest !== fleet.directory.digest) return { ...fleet, fleetInvalidated: true }

  const entries = page.entries.map(entry =>
    entry.spec.node_key === node.spec.node_key && node.version >= entry.version ? node : entry)
  return {
    ...fleet,
    directory: { ...fleet.directory, kv_delivery: directory.kv_delivery },
    node_page: { ...page, entries },
  }
}
