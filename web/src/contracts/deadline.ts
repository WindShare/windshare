import { linkAbortSignals } from './cancellation'

export function operationDeadlineSignal(
  parent: AbortSignal,
  remainingMilliseconds: number,
  timeoutReason: unknown,
): {
  readonly signal: AbortSignal
  readonly close: () => void
} {
  const controller = linkAbortSignals(parent)
  const timer = globalThis.setTimeout(() => {
    controller.abort(timeoutReason)
  }, Math.max(0, Math.ceil(remainingMilliseconds)))
  return {
    signal: controller.signal,
    close: () => {
      globalThis.clearTimeout(timer)
      controller.unlink()
    },
  }
}
