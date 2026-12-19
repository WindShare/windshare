const REFRESH_MS = 60_000
const MAX_RETRY_MS = 5 * REFRESH_MS

type ReadKind = 'refresh' | 'recheck'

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
  let active: { controller: AbortController; done: Promise<T | undefined>; kind: ReadKind } | undefined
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
      accept(result)
      return { result }
    } catch (reason) {
      if (!signal.aborted) failed(reason)
    }
  }

  // An extra observation shares in-flight work without moving the normal
  // deadline. A click or poll joining it takes ownership of the next deadline.
  function run(kind: ReadKind) {
    if (stopped || visibility.hidden) return Promise.resolve(undefined)
    if (kind === 'refresh') clearTimeout(timer)
    if (active) {
      if (kind === 'refresh') active.kind = kind
      return active.done
    }
    const controller = new AbortController()
    const done = sample(controller.signal).then(outcome => {
      if (controller.signal.aborted) return
      if (active?.kind === 'refresh') {
        needsPostWriteRead = false
        retryMs = outcome ? REFRESH_MS : Math.min(MAX_RETRY_MS, retryMs * 2)
        if (watching) timer = setTimeout(refresh, retryMs)
      }
      active = undefined
      return outcome?.result
    })
    active = { controller, done, kind }
    return done
  }

  function refresh() {
    return run('refresh')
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
    refresh, recheck: () => run('recheck'),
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
