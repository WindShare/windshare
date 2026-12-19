import type { AuthorityClient } from '../api'
import type { FleetSnapshot } from '../model'

// Start at the head so deleted nodes disappear and insertions can shift page
// boundaries. Publish only after the whole previously requested range succeeds.
export async function readFleet(api: Pick<AuthorityClient, 'fleet' | 'nodes' | 'nextOrder'>, pages: number, signal: AbortSignal) {
  const order = api.nextOrder()
  const { entries, next_cursor, ...overview } = await api.fleet(signal)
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
    node_page: { entries, next_cursor: cursor }, ...overview, nodePages, receivedAt: Date.now(), order,
  } satisfies FleetSnapshot
}
