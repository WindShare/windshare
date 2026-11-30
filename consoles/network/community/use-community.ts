import { useCallback, useEffect, useRef, useState } from 'react'
import type { Message } from '../../ui/locale'
import { messageOf } from '../../ui/request'
import type { AuthorityClient } from '../api'
import type { CommunitySnapshot } from '../model'

export interface CommunityResource {
  snapshot: CommunitySnapshot | undefined
  busy: boolean
  error: Message | null
  reload: () => Promise<void>
}

export function useCommunity(api: AuthorityClient, active: boolean): CommunityResource {
  const inflight = useRef<AbortController | null>(null)
  const hasSnapshot = useRef(false)
  const [snapshot, setSnapshot] = useState<CommunitySnapshot>()
  const [error, setError] = useState<Message | null>(null)
  const [busy, setBusy] = useState(active)
  const [wasActive, setWasActive] = useState(active)

  // Only sample automatically on first entry (or after an empty failed load) so
  // switching tabs to check official nodes preserves the last random Gossip draw.
  if (active !== wasActive) {
    setWasActive(active)
    if (active) {
      if (snapshot === undefined) {
        setBusy(true)
        setError(null)
      }
    } else {
      setBusy(false)
      setError(null)
    }
  }

  const start = useCallback((): Promise<void> => {
    inflight.current?.abort()
    const controller = new AbortController()
    inflight.current = controller
    return api.community(controller.signal).then(result => {
      if (!controller.signal.aborted) {
        hasSnapshot.current = true
        setSnapshot(result)
        setError(null)
      }
    }).catch(reason => {
      if (!controller.signal.aborted) {
        setError(messageOf(reason))
      }
    }).finally(() => {
      if (!controller.signal.aborted) setBusy(false)
    })
  }, [api])

  const reload = useCallback((): Promise<void> => {
    setBusy(true)
    setError(null)
    return start()
  }, [start])

  useEffect(() => {
    if (!active) {
      inflight.current?.abort()
      inflight.current = null
      return
    }
    if (!hasSnapshot.current) {
      void start()
    }
    return () => {
      inflight.current?.abort()
      inflight.current = null
    }
  }, [active, start])

  return { snapshot, busy, error, reload }
}
