import { useState } from 'react'
import type { AuthorityClient } from '../api'
import type { FleetAction, NodeDetails, NodeSnapshot, ReceivedSnapshot } from '../model'
import { applyPolicy, cachedNode, nodeObserved, policySaved } from './cache'
import type { ConsoleResource } from './use-fleet'
import { useMonitor } from './use-monitor'

interface Selection {
  id: string | undefined
  snapshot: NodeSnapshot | null | undefined
  receivedAt: number | null
  receipt?: NodeDetails
}

function selectNode(fleet: ReceivedSnapshot, id: string | undefined): Selection {
  const snapshot = id === undefined ? undefined : cachedNode(fleet, id)
  return { id, snapshot, receivedAt: snapshot ? fleet.receivedAt : null }
}

export function useNode(api: AuthorityClient, fleet: ReceivedSnapshot, resource: ConsoleResource, id?: string) {
  const [selection, select] = useState(() => selectNode(fleet, id))
  if (selection.id !== id) select(selectNode(fleet, id))

  // Keep a policy receipt separate so an in-flight read can still deliver
  // newer directory information even if it predates the policy change.
  const observation = useMonitor({
    source: selection.snapshot ?? selection,
    enabled: id !== undefined && !resource.busy,
    receivedAt: selection.receivedAt,
    read: signal => api.node(id ?? '', signal),
    accept: snapshot => {
      if (id === undefined) return
      const receivedAt = Date.now()
      select(current => {
        const receipt = current.receipt
        return snapshot && receipt && receipt.version > snapshot.node.version
          ? { id, snapshot, receivedAt, receipt }
          : { id, snapshot, receivedAt }
      })
      resource.update(current => current && nodeObserved(current, id, snapshot))
    },
  })

  function saved(receipt: NodeDetails) {
    select(current => {
      if (current.id !== receipt.spec.node_key || !current.snapshot) return current
      if (current.receipt && current.receipt.version >= receipt.version) return current
      return { ...current, receipt }
    })
    resource.update(current => current && policySaved(current, receipt))
  }

  async function managed(command: FleetAction) {
    resource.update(current => current && { ...current, fleetInvalidated: true })
    if (command.kind !== 'remove') await observation.refreshAfterWrite()
  }

  if (id === undefined) return
  const { snapshot, receipt } = selection
  return {
    id, api, directory: snapshot?.directory,
    node: snapshot && applyPolicy(snapshot.node, receipt),
    error: observation.error, refresh: observation.refresh, refreshing: observation.refreshing,
    policySaved: saved, managed,
  }
}

export type NodeView = NonNullable<ReturnType<typeof useNode>>
