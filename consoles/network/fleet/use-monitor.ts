import { useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import type { Message } from '../../ui/locale'
import { messageOf } from '../../ui/request'
import { monitor } from './monitor'

interface MonitorOptions<T> {
  scope: string | undefined
  watching: boolean
  receivedAt: number | null
  read: (signal: AbortSignal) => Promise<T>
  accept: (result: T) => void
}

export function useMonitor<T>({ scope, watching, receivedAt, read, accept }: MonitorOptions<T>) {
  const current = useRef<{ scope: string; observer: ReturnType<typeof monitor<T>> } | null>(null)
  const [failure, setFailure] = useState<{ scope: string; error: Message } | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const initial = useEffectEvent(() => ({ receivedAt, watching }))
  const fetchLatest = useEffectEvent(read)
  const apply = useEffectEvent(accept)

  // A resource lives for a route identity, independently of renders and unrelated reads.
  useLayoutEffect(() => {
    if (scope === undefined) return
    const observer = monitor({
      ...initial(),
      read: signal => fetchLatest(signal),
      accept: result => {
        setFailure(null)
        apply(result)
      },
      failed: reason => setFailure({ scope, error: messageOf(reason) }),
    })
    current.current = { scope, observer }
    return () => {
      current.current = null
      observer.stop()
    }
  }, [scope])
  useLayoutEffect(() => {
    current.current?.observer.watch(watching, receivedAt)
  }, [watching, receivedAt])

  async function refresh() {
    setRefreshing(true)
    try {
      await current.current?.observer.refresh()
    } finally {
      setRefreshing(false)
    }
  }
  function recheck() {
    return current.current?.observer.recheck()
  }
  function refreshAfterWrite(target: string) {
    if (current.current?.scope !== target) return
    setFailure(null)
    void current.current.observer.refreshAfterWrite()
  }
  const error = failure && failure.scope === scope ? failure.error : null
  return { error, refreshing, refresh, refreshAfterWrite, recheck }
}
