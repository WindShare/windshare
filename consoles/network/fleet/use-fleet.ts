import { useEffect, useLayoutEffect, useReducer, useRef, useState } from 'react'
import { useAction, type Feedback } from '../../ui/activity'
import type { AuthorityClient } from '../api'
import { networkCopy } from '../locales'
import type { FleetAction, FleetSnapshot, NodeReading, NodeReceipt, NodeSnapshot } from '../model'
import { committed, fleetObserved, fromFleet, managedDirectory, nodeObserved, pageObserved } from './cache'
import { deliveryChecks } from './delivery-checks'
import { readFleet } from './read'
import { useNode } from './use-node'
import { useMonitor } from './use-monitor'

const LIST = 'fleet'
const SUCCESS_MS = 5000
type Operation = FleetAction['kind'] | 'enroll'

type FleetView = 'list' | { node: string } | undefined

export function useFleet(api: AuthorityClient, incoming: FleetSnapshot, view: FleetView) {
  const [checks] = useState(() => deliveryChecks())
  const fleet = useList(api, incoming, view === 'list')
  const detail = useNode(api, fleet, typeof view === 'object' ? view.node : undefined)

  // Enrollment navigates immediately. Start only once the receipt and the
  // route have rendered together, so an old view cannot cancel the new head.
  useLayoutEffect(() => {
    if (fleet.lastManaged) checks.start(fleet.lastManaged)
    return checks.stop
  }, [checks, fleet.lastManaged])
  useLayoutEffect(() => {
    const read = view === 'list' ? async () => (await fleet.recheck())?.directory : detail?.recheck
    checks.observe(fleet.cache.head, read)
  })
  return { fleet, detail }
}

function useList(api: AuthorityClient, incoming: FleetSnapshot, watching: boolean) {
  const [cache, setCache] = useState(() => fromFleet(incoming))
  const [lastManaged, recordCommit] = useReducer(managedDirectory, undefined)
  const [feedback, setFeedback] = useState<Feedback | null>(null)
  const paging = useAction()
  const pendingPage = useRef<AbortController | null>(null)
  const { list, invalidated } = cache

  // Local console edits retain their observation, and a poll may already be newer.
  if (incoming.observation > list.observation) {
    setCache(current => fleetObserved(current, incoming))
  }

  useEffect(() => {
    if (!feedback) return
    const timeout = setTimeout(() => setFeedback(null), SUCCESS_MS)
    return () => clearTimeout(timeout)
  }, [feedback])

  const observation = useMonitor({
    scope: LIST, watching, receivedAt: invalidated ? null : list.receivedAt,
    read: signal => readFleet(api, list.nodePages, signal),
    accept: next => {
      paging.clearFeedback()
      setCache(current => fleetObserved(current, next))
    },
  })

  useEffect(() => () => pendingPage.current?.abort(), [watching, invalidated, list.observation])

  function loadMore() {
    const { next_cursor: cursor } = list.node_page
    if (!cursor) return
    void paging.run(async () => {
      const controller = new AbortController()
      pendingPage.current = controller
      const page = await api.nodes(cursor, controller.signal).catch(error => {
        if (!controller.signal.aborted) throw error
      })
      if (!page || controller.signal.aborted) return
      setCache(current => pageObserved(current, list.observation, page))
    })
  }

  function observed(id: string, sample: NodeReading) {
    setCache(current => nodeObserved(current, id, sample))
  }

  function save(receipt: NodeReceipt) {
    setCache(current => committed(current, receipt))
  }

  function managed(receipt: NodeReceipt, operation: Operation, alias: string) {
    save(receipt)
    recordCommit(receipt)
    setFeedback({ kind: 'success', message: {
      format: locale => networkCopy[locale].nodeCommitted[operation](alias),
    } })
    observation.refreshAfterWrite(LIST)
  }

  function enrolled(receipt: NodeReceipt<NodeSnapshot>) {
    managed(receipt, 'enroll', receipt.value.node.spec.alias)
  }

  return {
    ...observation, api, cache, lastManaged, feedback, enrolled, managed, observed, policySaved: save,
    loadMore, loading: paging.busy, pagingError: paging.feedback,
  }
}

export type Fleet = ReturnType<typeof useList>
