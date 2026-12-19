import type { AuthorityClient } from '../api'
import { decode } from '../identity'
import type { FleetAction, NodeReceipt } from '../model'
import { cachedNode } from './cache'
import type { Fleet } from './use-fleet'
import { useMonitor } from './use-monitor'

export function useNode(api: AuthorityClient, fleet: Fleet, id?: string) {
  const key = id && decode(id, 'node') ? id.trim() : undefined
  const sample = key === undefined ? undefined : cachedNode(fleet.cache, key)
  const directory = sample?.value?.directory
  // A partial list can advance beyond an off-page detail. Show the cached
  // node immediately, but recheck its membership without waiting a minute.
  const refreshDue = fleet.cache.invalidated || (directory && directory.digest !== fleet.cache.list.directory.digest)
  const observation = useMonitor({
    scope: key, watching: key !== undefined,
    // A bookmarked node may have been enrolled since the last complete list.
    receivedAt: refreshDue || !sample?.value ? null : sample.receivedAt,
    read: signal => api.node(key ?? '', signal),
    accept: result => {
      if (key !== undefined) fleet.observed(key, result)
    },
  })

  function managed(receipt: NodeReceipt, command: FleetAction, alias: string) {
    fleet.managed(receipt, command.kind, alias)
    if ('node' in receipt.value) observation.refreshAfterWrite(receipt.value.node.spec.node_key)
  }

  if (id === undefined) return
  return {
    id, api, directory, node: key === undefined ? null : sample?.value && sample.value.node,
    error: observation.error, refresh: observation.refresh, refreshing: observation.refreshing,
    recheck: async () => (await observation.recheck())?.value?.directory,
    policySaved: fleet.policySaved, managed,
  }
}

export type NodeView = NonNullable<ReturnType<typeof useNode>>
