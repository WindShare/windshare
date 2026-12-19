import type { useResource } from '../../ui/activity'
import type { AuthorityClient } from '../api'
import type { NodeDetails, NodeSnapshot, ReceivedSnapshot } from '../model'
import { mergeNodeEntries, readFleet } from './read'
import { useMonitor } from './use-monitor'

export type ConsoleResource = ReturnType<typeof useResource<ReceivedSnapshot | null>>

export function useFleet(api: AuthorityClient, snapshot: ReceivedSnapshot, resource: ConsoleResource, watching: boolean) {
  const read = (signal: AbortSignal) => readFleet(api, snapshot.nodePages, signal)
  const observation = useMonitor({
    source: snapshot, enabled: watching && !resource.busy, receivedAt: snapshot.receivedAt, read,
    accept: next => resource.update(current => current === snapshot ? { ...current, ...next } : current),
  })

  // Writes and explicit navigation must supersede any outstanding read, even
  // when the list is not visible. Preserve the rest of the console snapshot.
  function reload() {
    return resource.extend(async signal => ({ ...snapshot, ...await read(signal) }), (_, next) => next)
  }

  function loadMore() {
    const cursor = snapshot.node_page.next_cursor
    if (!cursor) return
    void resource.extend(async signal => {
      const page = await api.nodes(cursor, signal)
      const entries = mergeNodeEntries(snapshot.node_page.entries, page.entries)
      return { ...snapshot, nodePages: snapshot.nodePages + 1, node_page: { ...page, entries } }
    }, (_, next) => next)
  }

  function saved({ node, directory }: NodeSnapshot) {
    resource.update(current => {
      if (!current || current.directory.digest !== directory.digest) return current
      // A direct node URL can point outside the loaded range. Its delivery
      // observation still applies, but the rest of the fleet hasn't been sampled.
      const entries = current.node_page.entries.map(entry =>
        entry.spec.node_key === node.spec.node_key && node.version >= entry.version ? node : entry)
      // A policy save can finish after a manual refresh of the same revision.
      // Its node version is still useful, but its delivery observation is older.
      const publication = current.directory === snapshot.directory
        ? { ...current.directory, kv_delivery: directory.kv_delivery }
        : current.directory
      return { ...current, directory: publication, node_page: { ...current.node_page, entries } }
    })
  }

  function enrolled(next: NodeDetails) {
    resource.update(current => current && { ...current, node_page: {
      ...current.node_page, entries: mergeNodeEntries(current.node_page.entries, [next]),
    } })
  }

  return { ...observation, reload, loadMore, saved, enrolled }
}
