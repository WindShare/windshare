import { useEffect, useRef, useState } from 'react'
import { useAction, type Feedback } from '../../ui/activity'
import type { AuthorityClient } from '../api'
import { networkCopy } from '../locales'
import type { FleetAction, FleetSnapshot, NodeReceipt, NodeSnapshot } from '../model'
import { committed, fleetObserved, fromFleet, nodeObserved, pageObserved, type Observation } from './cache'
import { readFleet } from './read'
import { useMonitor } from './use-monitor'

const LIST = 'fleet'
const SUCCESS_MS = 5000
type Operation = FleetAction['kind'] | 'enroll'

export function useFleet(api: AuthorityClient, incoming: FleetSnapshot, watching: boolean) {
  const [cache, setCache] = useState(() => fromFleet(incoming))
  const [feedback, setFeedback] = useState<Feedback | null>(null)
  const paging = useAction()
  const pendingPage = useRef<AbortController | null>(null)
  const { list, invalidated } = cache

  // Polling can advance the list independently of the console snapshot.
  // Consume each console read once, even if its request started before a poll.
  const [consoleOrder, setConsoleOrder] = useState(incoming.order)
  if (incoming.order > consoleOrder) {
    setConsoleOrder(incoming.order)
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

  useEffect(() => () => pendingPage.current?.abort(), [watching, invalidated, list.order])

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
      setCache(current => pageObserved(current, list.order, page))
    })
  }

  function observed(id: string, sample: Observation) {
    setCache(current => nodeObserved(current, id, sample))
  }

  function save(receipt: NodeReceipt) {
    setCache(current => committed(current, receipt))
  }

  function managed(receipt: NodeReceipt, operation: Operation, alias: string) {
    save(receipt)
    setFeedback({ kind: 'success', message: {
      format: locale => networkCopy[locale].nodeCommitted[operation](alias),
    } })
    observation.refreshAfterWrite(LIST)
  }

  function enrolled(receipt: NodeReceipt<NodeSnapshot>) {
    managed(receipt, 'enroll', receipt.value.node.spec.alias)
  }

  return {
    ...observation, cache, feedback, enrolled, managed, observed, policySaved: save,
    loadMore, loading: paging.busy, pagingError: paging.feedback,
  }
}

export type Fleet = ReturnType<typeof useFleet>
