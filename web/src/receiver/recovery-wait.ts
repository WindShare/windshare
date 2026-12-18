import type { ReceiverReconnectActivity } from './connection-state'
import type { ReconnectClock } from './recovery-clock'
import type { RecoveryRetry } from './recovery-failure'
import type { RecoveryObservation } from './recovery-observation'
import type { RecoveryWake } from './recovery-wake'
import type { ReconnectIntent, RelayAttemptIntent } from './relay-selection/recovery'

/** A click before any ordinary route is eligible can only borrow the time
 * until the scheduled retry. It cannot replace that retry or restart backoff. */
export type RecoveryAttempt<Intent extends RelayAttemptIntent = ReconnectIntent> =
  | { readonly intent: Intent; readonly resumeAt?: never }
  | { readonly intent: 'retry'; readonly resumeAt: number }

export function manualRetry(now: number, eligibleAt: number, retryAt: number): RecoveryAttempt {
  return now < eligibleAt ? { intent: 'retry', resumeAt: retryAt } : { intent: 'retry' }
}

export interface RecoverySchedule {
  readonly automatic: RecoveryRetry | undefined
  readonly manual: RecoveryRetry | undefined
}

export interface RecoveryWaitPlan {
  readonly retryAt: number
  readonly mandatory?: Readonly<{
    readonly milliseconds: number
    readonly reason: 'capacity' | 'server' | 'bandwidth'
  }>
  readonly recheck?: Readonly<{ until: number; reason: 'server' | 'bandwidth' | 'backoff' }>
  readonly shareFloorAt?: number
}

export function planRecoveryWait(
  now: number,
  capacityDelay: number,
  backoff: number,
  { automatic: retry, manual }: RecoverySchedule,
): RecoveryWaitPlan {
  const retryDelay = Math.max(0, (retry?.retryAt ?? now) - now)
  // Share-not-ready polling hints still pace reconnects, but are not relay
  // outages and must not flash the service-cooldown banner.
  const serviceReason = manual?.reason === 'bandwidth' || manual?.reason === 'server' ? manual.reason : undefined
  const serviceDelay = serviceReason === undefined ? 0 : Math.max(0, (manual?.retryAt ?? now) - now)
  const mandatoryMilliseconds = Math.max(capacityDelay, serviceDelay)
  const retryAt = now + Math.max(capacityDelay, retryDelay, backoff)
  const mandatoryReason = serviceDelay >= capacityDelay && serviceReason !== undefined ? serviceReason : 'capacity'
  return Object.freeze({
    retryAt,
    ...(mandatoryMilliseconds > 0
      ? { mandatory: Object.freeze({ milliseconds: mandatoryMilliseconds, reason: mandatoryReason }) }
      : {}),
    ...(retry && retryDelay > Math.max(capacityDelay, (manual?.retryAt ?? now) - now)
      ? { recheck: { until: retry.retryAt, reason: retry.reason === 'share_not_ready' ? 'backoff' as const : retry.reason } }
      : {}),
    ...(manual?.reason === 'share_not_ready' && manual.retryAt > now ? { shareFloorAt: manual.retryAt } : {}),
  })
}

type WaitReason = NonNullable<RecoveryObservation['waitReason']>

interface RecoveryWait {
  readonly signal: AbortSignal
  readonly clock: ReconnectClock
  readonly manualWake: RecoveryWake
  readonly backoffWake: RecoveryWake
  readonly observe: (activity: ReceiverReconnectActivity, reason: WaitReason, milliseconds: number) => void
}

export async function waitForRecovery(plan: RecoveryWaitPlan, wait: RecoveryWait): Promise<RecoveryAttempt> {
  const { clock, signal, observe } = wait
  const { mandatory, recheck, retryAt, shareFloorAt } = plan
  if (mandatory !== undefined) {
    observe({ kind: 'waiting', reason: mandatory.reason, retryAt }, mandatory.reason, mandatory.milliseconds)
    await clock.sleep(mandatory.milliseconds, signal)
  }
  // Only a deliberate click may refresh a stop before the next automatic
  // attempt. Arm the wake before publishing to synchronous observers.
  if (recheck !== undefined && recheck.until > clock.now()) {
    const delay = recheck.until - clock.now()
    const pending = wait.manualWake.sleep(clock, delay, signal)
    observe({ kind: 'waiting', reason: recheck.reason, retryAt, manualRetry: 'recheck-stop' },
      recheck.reason === 'backoff' ? 'share_not_ready' : recheck.reason, delay)
    if (await pending === 'retry') return manualRetry(clock.now(), recheck.until, retryAt)
  }
  let intent: ReconnectIntent = 'automatic'
  const remaining = retryAt - clock.now()
  if (remaining > 0) {
    const pending = wait.backoffWake.sleep(clock, remaining, signal)
    const reason = shareFloorAt !== undefined && clock.now() < shareFloorAt ? 'share_not_ready' : 'backoff'
    observe({ kind: 'waiting', reason: 'backoff', retryAt }, reason, remaining)
    if (await pending === 'retry') intent = 'retry'
  }
  // An early wake can shorten local backoff but cannot bypass sender polling.
  if (shareFloorAt !== undefined && shareFloorAt > clock.now()) {
    const delay = shareFloorAt - clock.now()
    observe({ kind: 'connecting' }, 'share_not_ready', delay)
    await clock.sleep(delay, signal)
  }
  return { intent }
}
