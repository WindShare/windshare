import { useEffect, useRef, useState } from 'react'
import { useAction, type Feedback } from '../../ui/activity'
import type { AuthorityClient } from '../api'
import { networkCopy } from '../locales'
import type { FleetAction, FleetSnapshot, NodeCommit, NodeSnapshot } from '../model'
import { committed, fleetObserved, fromFleet, nodeObserved, type Observation } from './cache'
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
  const newer = fleetObserved(cache, incoming)
  if (newer !== cache) setCache(newer)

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
    const { next_cursor: cursor, entries } = list.node_page
    if (!cursor) return
    void paging.run(async () => {
      const controller = new AbortController()
      pendingPage.current = controller
      const page = await api.nodes(cursor, controller.signal).catch(error => {
        if (!controller.signal.aborted) throw error
      })
      if (!page || controller.signal.aborted) return
      // Page cursors are only meaningful for the range that issued them.
      setCache(current => current.list.order !== list.order || current.invalidated ? current : {
        ...current, list: { ...current.list, nodePages: list.nodePages + 1,
          node_page: { ...page, entries: [...entries, ...page.entries] } },
      })
    })
  }

  function observed(id: string, sample: Observation) {
    setCache(current => nodeObserved(current, id, sample))
  }

  function save(receipt: NodeCommit) {
    const order = api.nextOrder()
    const receivedAt = Date.now()
    setCache(current => committed(current, receipt, order, receivedAt))
  }

  function managed(receipt: NodeCommit, operation: Operation, alias: string) {
    save(receipt)
    setFeedback({ kind: 'success', message: {
      format: locale => networkCopy[locale].nodeCommitted[operation](alias),
    } })
    observation.refreshAfterWrite(LIST)
  }

  function enrolled(receipt: NodeSnapshot) {
    managed(receipt, 'enroll', receipt.node.spec.alias)
  }

  return {
    ...observation, cache, feedback, enrolled, managed, observed, policySaved: save,
    loadMore, loading: paging.busy, pagingError: paging.feedback,
  }
}

export type Fleet = ReturnType<typeof useFleet>
