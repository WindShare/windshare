import type { AuthorityClient } from '../api'
import type { NodeDetails, ReceivedSnapshot } from '../model'

export function mergeNodeEntries(current: NodeDetails[], received: NodeDetails[]) {
  const byKey = new Map(current.map(entry => [entry.spec.node_key, entry]))
  for (const entry of received) {
    const key = entry.spec.node_key
    const cached = byKey.get(key)
    // A report and its authority-computed freshness belong to the same receipt.
    if (!cached || entry.version >= cached.version) byKey.set(key, entry)
  }
  return [...byKey.values()]
}

// Start at the head so deleted nodes disappear and insertions can shift page
// boundaries. Publish only after the whole previously requested range succeeds.
export async function readFleet(api: Pick<AuthorityClient, 'fleet' | 'nodes'>, pages: number, signal: AbortSignal) {
  const { directory, account_count, entries, next_cursor } = await api.fleet(signal)
  let cursor = next_cursor
  let nodePages = 1
  while (cursor && nodePages < pages) {
    signal.throwIfAborted()
    const next = await api.nodes(cursor, signal)
    entries.push(...next.entries)
    cursor = next.next_cursor
    nodePages++
  }
  return {
    node_page: { entries, next_cursor: cursor }, directory, account_count, nodePages, receivedAt: Date.now(),
  } satisfies Partial<ReceivedSnapshot>
}
