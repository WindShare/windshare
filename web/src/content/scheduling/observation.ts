import type { BlockDispatchObservation, BlockSchedulingObservation } from '../lane-set'
import type { ContentAdmission } from './admission'
import type { BlockReceiveAdmission } from './receive-window'
import type { RescueReason } from './exploration'
import type { ContentLane, FrontierOverride } from './selection'

export type CreditWait = Readonly<{
  afterMilliseconds: number
  laneId: number
  laneEpoch: number
  availableLaneId: number
  availableLaneEpoch: number
  frontier?: FrontierOverride
}>

// The final ranking may no longer contain the comparison that led us to wait.
// Record one point in time, never attribute the entire queue delay to it.
export class CreditWaitTrace {
  first?: CreditWait
  readonly #queuedAt: number

  constructor(queuedAt: number) { this.#queuedAt = queuedAt }

  observe(now: number, ordered: readonly ContentLane[], preferred: ContentLane, frontier?: FrontierOverride): void {
    if (this.first || ordered.length < 2) return
    const spare = ordered.find(lane => lane !== preferred && lane.receive.available)
    if (!spare) return
    this.first = {
      afterMilliseconds: now - this.#queuedAt,
      laneId: preferred.lane.id, laneEpoch: preferred.laneEpoch,
      availableLaneId: spare.lane.id, availableLaneEpoch: spare.laneEpoch,
      ...(frontier && { frontier }),
    }
  }
}

export type RescueBlocker = 'no-candidate' | 'no-longer-justified' | 'receive-credit' | 'rescue-budget' | 'capacity'

export interface RescueTrace {
  readonly primaryDispatchSequence: number
  readonly trigger: RescueReason
  readonly queuedAt: number
  firstBlocker?: RescueBlocker
}

export interface RescueWithdrawal {
  readonly laneId: number
  readonly laneEpoch: number
  readonly primaryDispatchSequence: number
  readonly rescueTrigger: RescueReason
  readonly rescueFirstBlocker?: RescueBlocker
  readonly cause: 'primary-won' | 'cancelled' | 'admission-failed'
  readonly waitedMilliseconds: number
}

export interface SchedulingObservers {
  readonly onBlockScheduled?: (observation: BlockSchedulingObservation) => void
  readonly onRescueWithdrawn?: (observation: RescueWithdrawal) => void
  readonly schedulingTraceEnabled?: () => boolean
}

export class SchedulingDiagnostics {
  readonly #observers: SchedulingObservers

  constructor(observers: SchedulingObservers) { this.#observers = observers }

  get enabled(): boolean {
    try {
      return this.#observers.schedulingTraceEnabled?.() ??
        (this.#observers.onBlockScheduled !== undefined || this.#observers.onRescueWithdrawn !== undefined)
    } catch { return false }
  }

  scheduled(dispatch: BlockDispatchObservation, choice: ContentAdmission, admission: BlockReceiveAdmission): void {
    if (!this.enabled) return
    const { lane, purpose, expected, frontier, firstCreditWait, rescueReason, rescueTrace } = choice
    try {
      this.#observers.onBlockScheduled?.(Object.freeze({
        ...dispatch, purpose, expectedMilliseconds: expected.milliseconds, deliveryEvidence: expected.evidence,
        ...(frontier && { frontier }), ...(firstCreditWait && { firstCreditWait }),
        ...(rescueReason && { rescueReason }),
        ...(rescueTrace && { primaryDispatchSequence: rescueTrace.primaryDispatchSequence }),
        ...(rescueTrace?.firstBlocker && { rescueFirstBlocker: rescueTrace.firstBlocker }),
        admission, pendingBytes: lane.performance.pendingBytes, bytesPerSecond: lane.performance.bytesPerSecond,
      }))
    } catch { /* Observers cannot redirect authenticated work. */ }
  }

  withdrawn(primary: ContentLane, trace: RescueTrace, cause: RescueWithdrawal['cause'], now: number): void {
    if (!this.enabled) return
    try {
      this.#observers.onRescueWithdrawn?.({
        laneId: primary.lane.id, laneEpoch: primary.laneEpoch, primaryDispatchSequence: trace.primaryDispatchSequence,
        rescueTrigger: trace.trigger, cause, waitedMilliseconds: now - trace.queuedAt,
        ...(trace.firstBlocker && { rescueFirstBlocker: trace.firstBlocker }),
      })
    } catch { /* Cancellation must release capacity even if diagnostics fail. */ }
  }
}
