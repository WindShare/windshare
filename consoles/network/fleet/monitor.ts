const REFRESH_MS = 60_000
const MAX_RETRY_MS = 5 * REFRESH_MS

interface Observation<T> {
  receivedAt: number | null
  read: (signal: AbortSignal) => Promise<T>
  accept: (result: T) => void
  failed: (reason: unknown) => void
}

export function monitor<T>({ receivedAt, read, accept, failed }: Observation<T>,
  visibility: Pick<Document, 'hidden' | 'addEventListener' | 'removeEventListener'> = document) {
  let timer: ReturnType<typeof setTimeout> | undefined
  let active: { controller: AbortController; done: Promise<void> } | undefined
  let retryMs = REFRESH_MS
  let stopped = false

  function pause() {
    clearTimeout(timer)
    active?.controller.abort()
    active = undefined
  }

  async function sample(signal: AbortSignal) {
    try {
      const result = await read(signal)
      if (signal.aborted) return
      retryMs = REFRESH_MS
      accept(result)
    } catch (reason) {
      if (signal.aborted) return
      retryMs = Math.min(MAX_RETRY_MS, retryMs * 2)
      failed(reason)
    }
  }

  // A click during an automatic read joins it. Scheduling from completion
  // also prevents slow responses from creating a backlog.
  function refresh(): Promise<void> {
    if (stopped || visibility.hidden) return Promise.resolve()
    if (active) return active.done
    clearTimeout(timer)
    const controller = new AbortController()
    const done = sample(controller.signal).finally(() => {
      if (controller.signal.aborted) return
      active = undefined
      timer = setTimeout(refresh, retryMs)
    })
    active = { controller, done }
    return done
  }

  function visibilityChanged() {
    if (visibility.hidden) pause()
    else void refresh()
  }

  if (!visibility.hidden) {
    const age = receivedAt === null ? REFRESH_MS : Math.max(0, Date.now() - receivedAt)
    timer = setTimeout(refresh, Math.max(0, REFRESH_MS - age))
  }
  visibility.addEventListener('visibilitychange', visibilityChanged)
  return {
    refresh,
    // A read started before a committed mutation cannot confirm its effect.
    refreshAfterWrite() {
      pause()
      return refresh()
    },
    stop() {
      stopped = true
      pause()
      visibility.removeEventListener('visibilitychange', visibilityChanged)
    },
  }
}
