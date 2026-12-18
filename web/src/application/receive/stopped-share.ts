import { canReopenPersistedState } from '../../output/backends/contract'
import { browserOPFSEnvironment } from '../../output/backends/opfs'
import { settleStoppedShareTask } from '../../output/backends/stopped-share'
import { diagnosticBackendName, emitOutputTrace } from '../../output/diagnostics'
import { taskLockName } from '../../output/store/tab-lock'
import type { ReceiveTaskRecord } from '../../output/store/types'
import { classifyNativeError } from '../../transfer/fault'
import type { JoinedBrowserShare } from '../browser-share/gateway'
import type { RetainedTaskEnvironment } from './retained'

type ShareIdentity = Pick<JoinedBrowserShare['descriptor'], 'shareInstanceId' | 'syntheticRootId'>

function belongsToShare(task: ReceiveTaskRecord, share: ShareIdentity): boolean {
  return task.shareInstance === share.shareInstanceId && task.selection.shareInstance === share.shareInstanceId &&
    task.selection.syntheticRoot === share.syntheticRootId
}

export async function retireStoppedShare(
  env: RetainedTaskEnvironment,
  share: ShareIdentity,
  onSettled: (record: ReceiveTaskRecord) => void,
): Promise<void> {
  const { store, signal, outputTrace } = env
  const scope = { share_instance_id: share.shareInstanceId, operation: 'share_stopped' }
  const records = await store.listTasksByShare(share.shareInstanceId)
  const candidates = records.filter(task => task.backend !== 'portable' && canReopenPersistedState(task.lifecycle))
  emitOutputTrace(outputTrace, 'cleanup', { ...scope, transition: 'started', candidates: candidates.length })

  // A pause may still be flushing, or another tab may be completing the file. Wait independently
  // for each writer and re-read under its lock. Closing the page cancels outstanding waits.
  await Promise.all(candidates.map(async ({ taskId, backend }) => {
    const context = { ...scope, task_id: taskId, backend: diagnosticBackendName(backend) }
    try {
      const locks = (backend === 'opfs' ? env.opfsEnv?.locks : undefined) ?? env.locks ?? globalThis.navigator?.locks
      if (locks === undefined) {
        emitOutputTrace(outputTrace, 'cleanup', { ...context, transition: 'locks_unavailable' })
        return
      }
      const record = await locks.request(taskLockName(taskId), { mode: 'exclusive', ...(signal === undefined ? {} : { signal }) }, async lock => {
        if (!lock || signal?.aborted) return
        const current = await store.getTask(taskId)
        if (current === undefined || current.backend !== backend || !belongsToShare(current, share)) return
        if (!canReopenPersistedState(current.lifecycle)) return current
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
