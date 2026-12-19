import type { useResource } from '../../ui/activity'
import type { AuthorityClient } from '../api'
import type { NodeDetails, ReceivedSnapshot } from '../model'
import { mergeNodeEntries, readFleet } from './read'
import { useMonitor } from './use-monitor'

export type ConsoleResource = ReturnType<typeof useResource<ReceivedSnapshot | null>>

export function useFleet(api: AuthorityClient, snapshot: ReceivedSnapshot, resource: ConsoleResource, watching: boolean) {
  const read = (signal: AbortSignal) => readFleet(api, snapshot.nodePages, signal)
  const observation = useMonitor({
    source: snapshot, enabled: watching && !resource.busy, read,
    receivedAt: snapshot.fleetInvalidated ? null : snapshot.receivedAt,
    accept: next => resource.update(current => current === snapshot ? { ...current, ...next } : current),
  })

  // Enrollment can change page boundaries while the list is hidden.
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

  function enrolled(next: NodeDetails) {
    resource.update(current => current && { ...current, fleetInvalidated: true, node_page: {
      ...current.node_page, entries: mergeNodeEntries(current.node_page.entries, [next]),
    } })
  }

  return { ...observation, reload, loadMore, enrolled }
}
