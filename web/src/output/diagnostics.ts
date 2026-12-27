import type { InterruptedOutput } from '../transfer/fault'
import type { SaveBackendKind } from './model/offers'

export type OutputDiagnosticBackend = 'file_system_access' | 'origin_private' | 'portable'

export interface OutputTraceEvent {
  readonly eventName:
    | 'output_reservation'
    | 'file_pipeline'
    | 'output_write'
    | 'checkpoint'
    | 'settlement'
    | 'publication'
    | 'continuation'
    | 'reopen'
    | 'cleanup'
  readonly payload: Readonly<Record<string, unknown>>
}

export interface OutputTraceSource {
  readonly current: ((event: OutputTraceEvent) => void) | undefined
}

export interface OutputDiagnosticsPorts {
  readonly backend: OutputDiagnosticBackend
  readonly trace?: OutputTraceSource
}

export function diagnosticBackendName(kind: SaveBackendKind): OutputDiagnosticBackend {
  if (kind === 'fsa') return 'file_system_access'
  if (kind === 'opfs') return 'origin_private'
  return 'portable'
}

// Project the decision made by the writer or the locked history lookup.
// Recovery scopes and their candidate fingerprints stay local to the task.
export function interruptionFields(decision: InterruptedOutput) {
  const { action, reason } = decision
  if (decision.action === 'retire') {
    return { action, reason, evidence: reason, relay_coverage: reason === 'sender-stopped' ? 'not_applicable' : 'complete' }
  }
  if (!('evidence' in decision)) return { action, reason }
  const { evidence } = decision
  let coverage = 'unknown'
  if (evidence === 'sender-stopped') coverage = 'not_applicable'
  else if (reason === 'original-relays-not-covered') coverage = 'incomplete'
  return { action, reason, evidence, relay_coverage: coverage }
}

export function emitOutputTrace(
  trace: OutputTraceSource | undefined,
  eventName: OutputTraceEvent['eventName'],
  payload: Readonly<Record<string, unknown>>,
): void {
  try {
    trace?.current?.(Object.freeze({ eventName, payload: Object.freeze({ ...payload }) }))
  } catch {
    // Observability cannot affect storage or transfer outcomes.
  }
}
