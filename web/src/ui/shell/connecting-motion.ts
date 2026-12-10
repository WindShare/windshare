/**
 * Preserves CSS animation phase across the OpeningView -> InitialJoinCard remount
 * without coupling DocumentRuntime's lazy-loading boundary to receiver UI state.
 */
const MOTION_HANDOFF_WINDOW_MS = 15_000

function defaultNow(): number {
  return typeof performance === 'undefined' ? Date.now() : performance.now()
}

let motionOriginMs: number | null = null

export function beginConnectingMotion(now: () => number = defaultNow): number {
  const current = now()
  if (motionOriginMs === null || current < motionOriginMs || current - motionOriginMs > MOTION_HANDOFF_WINDOW_MS) {
    motionOriginMs = current
    return 0
  }
  return -Math.round(current - motionOriginMs)
}

export function readConnectingMotionDelayMs(now: () => number = defaultNow): number {
  if (motionOriginMs === null) return 0
  const elapsed = now() - motionOriginMs
  if (elapsed < 0 || elapsed > MOTION_HANDOFF_WINDOW_MS) {
    motionOriginMs = null
    return 0
  }
  return -Math.round(elapsed)
}

export function resetConnectingMotion(): void {
  motionOriginMs = null
}
