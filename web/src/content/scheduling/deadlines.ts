export { operationDeadlineSignal } from '../../contracts/deadline'

export function delayWithAbort(milliseconds: number, signal: AbortSignal): Promise<void> {
  signal.throwIfAborted()
  return new Promise((resolve, reject) => {
    const timer = globalThis.setTimeout(() => {
      signal.removeEventListener('abort', abort)
      resolve()
    }, Math.max(0, Math.ceil(milliseconds)))
    const abort = () => {
      globalThis.clearTimeout(timer)
      reject(signal.reason ?? new DOMException('Lease renewal retry aborted', 'AbortError'))
    }
    signal.addEventListener('abort', abort, { once: true })
  })
}
