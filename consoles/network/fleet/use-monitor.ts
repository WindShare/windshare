import { useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import { monitor } from './monitor'

interface MonitorOptions<T> {
  source: object
  enabled: boolean
  receivedAt?: number
  read: (signal: AbortSignal) => Promise<T>
  accept: (result: T) => void
}

// Cancel on the commit that changes the resource, before a late response
// can replace a write receipt or a newly loaded page.
export function useMonitor<T>({ source, enabled, receivedAt, read, accept }: MonitorOptions<T>) {
  const current = useRef<ReturnType<typeof monitor> | null>(null)
  const [staleSource, setStaleSource] = useState<object | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const fetchLatest = useEffectEvent(read)
  const apply = useEffectEvent(accept)
  useLayoutEffect(() => {
    if (!enabled) return
    const observer = monitor({
      receivedAt: receivedAt ?? Date.now(),
      read: signal => fetchLatest(signal),
      accept: result => {
        setStaleSource(null)
        apply(result)
      },
      failed: () => setStaleSource(source),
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
  return { stale: staleSource === source, refreshing, refresh }
}
