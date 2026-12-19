import type { AuthorityClient } from '../api'
import type { FleetAction, NodeReceipt } from '../model'
import { cachedNode } from './cache'
import type { Fleet } from './use-fleet'
import { useMonitor } from './use-monitor'

export function useNode(api: AuthorityClient, fleet: Fleet, id?: string) {
  const sample = id === undefined ? undefined : cachedNode(fleet.cache, id)
  const directory = sample?.value?.directory
  // A partial list can advance beyond an off-page detail. Show the cached
  // node immediately, but recheck its membership without waiting a minute.
  const refreshDue = fleet.cache.invalidated || (directory && directory.digest !== fleet.cache.list.directory.digest)
  const observation = useMonitor({
    scope: id, watching: id !== undefined,
    receivedAt: refreshDue ? null : sample?.receivedAt ?? null,
    read: async signal => {
      const order = api.nextOrder()
      const value = await api.node(id ?? '', signal)
      return { order, value, receivedAt: Date.now() }
    },
    accept: result => {
      if (id !== undefined) fleet.observed(id, result)
    },
  })

  function managed(receipt: NodeReceipt, command: FleetAction, alias: string) {
    fleet.managed(receipt, command.kind, alias)
    if ('node' in receipt.value) observation.refreshAfterWrite(receipt.value.node.spec.node_key)
  }

  if (id === undefined) return
  return {
    id, api, directory, node: sample?.value && sample.value.node,
    error: observation.error, refresh: observation.refresh, refreshing: observation.refreshing,
    policySaved: fleet.policySaved, managed,
  }
}

export type NodeView = NonNullable<ReturnType<typeof useNode>>
