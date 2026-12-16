/** A child operation can finish long before its session. Close it on success
 * or failure so the session never retains listeners from completed work.
 * Older WebKit has AbortController but lacks AbortSignal.any. */
export function linkAbortSignals(...sources: readonly (AbortSignal | undefined)[]) {
  const controller = new AbortController()

  function close(): void {
    for (const source of sources) source?.removeEventListener('abort', onAbort)
  }

  function abort(reason?: unknown): void {
    close()
    controller.abort(reason)
  }

  function onAbort(this: AbortSignal): void {
    abort(this.reason)
  }

  for (const source of sources) {
    if (source === undefined) continue
    if (source.aborted) {
      abort(source.reason)
      break
    }
    source.addEventListener('abort', onAbort)
  }
  return { signal: controller.signal, abort, close }
}
