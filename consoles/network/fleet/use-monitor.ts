import { useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import type { Message } from '../../ui/locale'
import { messageOf } from '../../ui/request'
import { monitor } from './monitor'

interface MonitorOptions<T> {
  source: object
  enabled: boolean
  receivedAt: number | null
  read: (signal: AbortSignal) => Promise<T>
  accept: (result: T) => void
}

// Cancel on the commit that changes the selection or page so a late
// response cannot land in the next view.
export function useMonitor<T>({ source, enabled, receivedAt, read, accept }: MonitorOptions<T>) {
  const current = useRef<ReturnType<typeof monitor> | null>(null)
  const [failure, setFailure] = useState<{ source: object; error: Message } | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const fetchLatest = useEffectEvent(read)
  const apply = useEffectEvent(accept)
  useLayoutEffect(() => {
    if (!enabled) return
    const observer = monitor({
      receivedAt,
      read: signal => fetchLatest(signal),
      accept: result => {
        setFailure(null)
        apply(result)
      },
      failed: reason => setFailure({ source, error: messageOf(reason) }),
    })
    current.current = observer
    return () => {
      current.current = null
      observer.stop()
    }
  }, [source, enabled, receivedAt])

  // Only explicit refreshes should show progress or disable the button.
  async function refresh() {
    setRefreshing(true)
    try {
      await current.current?.refresh()
    } finally {
      setRefreshing(false)
    }
  }
  const error = failure?.source === source ? failure.error : null
  const refreshAfterWrite = () => current.current?.refreshAfterWrite() ?? Promise.resolve()
  return { error, refreshing, refresh, refreshAfterWrite }
}
