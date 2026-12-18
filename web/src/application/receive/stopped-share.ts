import { canReopenPersistedState } from '../../output/backends/contract'
import { browserOPFSEnvironment } from '../../output/backends/opfs'
import { settleStoppedShareTask } from '../../output/backends/stopped-share'
import { diagnosticBackendName, emitOutputTrace, interruptionFields } from '../../output/diagnostics'
import { taskLockName } from '../../output/store/tab-lock'
import type { ReceiveTaskRecord } from '../../output/store/types'
import { classifyNativeError } from '../../transfer/fault'
import { checkpointDecision, type RecoveryScope, type ShareStopEvidence } from '../../transfer/recovery-scope'
import type { JoinedBrowserShare } from '../browser-share/gateway'
import type { RetainedTaskEnvironment } from './retained'

type ShareIdentity = Pick<JoinedBrowserShare['descriptor'], 'shareInstanceId' | 'syntheticRootId'>

export type StoppedShare = { readonly evidence: ShareStopEvidence } & (
  | { readonly descriptor: ShareIdentity; readonly scope: RecoveryScope | undefined }
  | { readonly descriptor?: never; readonly scope: RecoveryScope }
)

function belongsToShare(task: ReceiveTaskRecord, stop: StoppedShare): boolean {
  if (task.shareInstance !== task.selection.shareInstance) return false
  const share = stop.descriptor
  if (!share) return task.recoveryScope?.share === stop.scope.share
  return task.shareInstance === share.shareInstanceId && task.selection.syntheticRoot === share.syntheticRootId
}

export async function retireStoppedShare(
  env: RetainedTaskEnvironment,
  stop: StoppedShare,
  onSettled: (record: ReceiveTaskRecord) => void,
): Promise<void> {
  const { store, signal, outputTrace } = env
  const scope = { operation: 'share_stopped', evidence: stop.evidence, joined: !!stop.descriptor }
  // Before admission the encrypted descriptor is unavailable. Only a confirmed stop needs
  // this fallback over task metadata, never a normal join or a scan of the file store.
  const records = stop.descriptor ? await store.listTasksByShare(stop.descriptor.shareInstanceId) : await store.listTasks()
  const candidates = records.filter(task => task.backend !== 'portable' && canReopenPersistedState(task.lifecycle) &&
    belongsToShare(task, stop))
  emitOutputTrace(outputTrace, 'cleanup', {
    ...scope, share_instance_id: stop.descriptor?.shareInstanceId, transition: 'started', candidates: candidates.length,
  })

  // A pause may still be flushing, or another tab may be completing the file. Wait independently
  // for each writer and re-read under its lock. Closing the page cancels outstanding waits.
  await Promise.all(candidates.map(async ({ taskId, backend, shareInstance }) => {
    const context = { ...scope, task_id: taskId, share_instance_id: shareInstance, backend: diagnosticBackendName(backend) }
    try {
      const locks = (backend === 'opfs' ? env.opfsEnv?.locks : undefined) ?? env.locks ?? globalThis.navigator?.locks
      if (locks === undefined) {
        emitOutputTrace(outputTrace, 'cleanup', { ...context, transition: 'locks_unavailable' })
        return
      }
      const record = await locks.request(taskLockName(taskId), { mode: 'exclusive', ...(signal === undefined ? {} : { signal }) }, async lock => {
        if (!lock || signal?.aborted) return
        const current = await store.getTask(taskId)
        if (current === undefined || current.backend !== backend || !belongsToShare(current, stop)) {
          emitOutputTrace(outputTrace, 'cleanup', {
            ...context, transition: 'skipped', reason: current === undefined ? 'task_missing' : 'identity_changed',
          })
          return
        }
        if (!canReopenPersistedState(current.lifecycle)) {
          emitOutputTrace(outputTrace, 'cleanup', { ...context, transition: 'skipped', reason: 'already_settled' })
          return current
        }
        const decision = checkpointDecision(stop.evidence, { current: stop.scope, original: current.recoveryScope })
        emitOutputTrace(outputTrace, 'cleanup', { ...context, transition: 'checkpoint_decision', ...interruptionFields(decision) })
        if (decision.action === 'retain') return
        return settleStoppedShareTask(current, {
          store,
          opfs: () => env.opfsEnv ?? browserOPFSEnvironment(env.windowPort.navigator?.storage, locks),
          ...(outputTrace === undefined ? {} : { trace: outputTrace }),
        })
      })
      if (record === undefined || signal?.aborted) return
      emitOutputTrace(outputTrace, 'settlement', { ...context, transition: 'reconciled', lifecycle: record.lifecycle.kind })
      onSettled(record)
    } catch (error) {
      if (!signal?.aborted) emitOutputTrace(outputTrace, 'cleanup', {
        ...context, transition: 'failed', error_class: classifyNativeError(error),
      })
    }
  }))
}
