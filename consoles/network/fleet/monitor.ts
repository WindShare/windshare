const REFRESH_MS = 60_000
const MAX_RETRY_MS = 5 * REFRESH_MS

interface Observation<T> {
  receivedAt: number | null
  watching?: boolean
  read: (signal: AbortSignal) => Promise<T>
  accept: (result: T) => void
  failed: (reason: unknown) => void
}

export function monitor<T>({ receivedAt, watching = true, read, accept, failed }: Observation<T>,
  visibility: Pick<Document, 'hidden' | 'addEventListener' | 'removeEventListener'> = document) {
  let timer: ReturnType<typeof setTimeout> | undefined
  let active: { controller: AbortController; done: Promise<void> } | undefined
  let retryMs = REFRESH_MS
  let stopped = false
  let needsPostWriteRead = false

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
      needsPostWriteRead = false
      if (watching) timer = setTimeout(refresh, retryMs)
    })
    active = { controller, done }
    return done
  }

  function visibilityChanged() {
    if (visibility.hidden) pause()
    else if (watching || needsPostWriteRead) void refresh()
  }

  function schedule(lastSample: number | null) {
    if (!watching || visibility.hidden || active) return
    const age = lastSample === null ? REFRESH_MS : Math.max(0, Date.now() - lastSample)
    timer = setTimeout(refresh, Math.max(0, REFRESH_MS - age))
  }

  schedule(receivedAt)
  visibility.addEventListener('visibilitychange', visibilityChanged)
  return {
    refresh,
    // Changing views must not cancel or duplicate a post-commit list read.
    watch(enabled: boolean, lastSample: number | null) {
      if (enabled === watching || stopped) return
      watching = enabled
      if (watching) schedule(lastSample)
      else if (!needsPostWriteRead) pause()
    },
    // A read started before a committed mutation cannot confirm its effect.
    refreshAfterWrite() {
      pause()
      needsPostWriteRead = true
      return refresh()
    },
    stop() {
      stopped = true
      pause()
      visibility.removeEventListener('visibilitychange', visibilityChanged)
    },
  }
}
