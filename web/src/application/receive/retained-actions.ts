import { safeIndexedDB, type BrowserOutputWindow, type OutputSessionHandle } from '../../output/backends/contract'
import { loadFSARestorePlan, writeFSARestoreArtifact } from '../../output/backends/fsa-restore'
import type { OPFSEnvironment } from '../../output/backends/opfs'
import { diagnosticBackendName, emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import type {
  RestorePlatform,
  SafeNameRestoreExportResult,
  SafeNameRestorePrepared,
} from '../../output/model'
import { formatInlineRestoreCommand } from '../../output/names/restore-plan'
import { ReceiveStore } from '../../output/store/database'
import { TaskBusyError } from '../../output/store/tab-lock'
import { classifyNativeError, isPermissionDeniedError, isQuotaExceededError } from '../../transfer/fault'
import {
  artifactRootPath,
  discoveryPathHintsForArtifact,
  policyFromSelectionSpec,
} from '../../transfer/selection'
import type { JoinedBrowserShare, StoppedShare } from '../browser-share/gateway'
import type { TerminalConnectionBlock } from './contracts'
import type { ExecutionState, RetainedLocalCommand, WorkspaceTask } from './execution-state'
import type { ReceiveStorage, ReceiveStoreAccess } from './receive-storage'
import { discardVisitCopy, executeRetainedTaskAction, reopenRetainedTask, retainedSnapshot, retainedTaskEnvironment } from './retained'
import type { RetainedTaskInventory } from './retained-inventory'
import type { SessionRunInput } from './session-runner'
import { ReceiveBlockedError } from './single-file'
import { retireStoppedShare } from './stopped-share'
import type { BrowserCopy, VisitCopies } from './visit-copies'

export interface RetainedActionCallbacks {
  readonly onActivated?: () => void
  readonly onCompleted?: () => void
  readonly onError?: (error: unknown) => void
}

export interface RetainedTaskActionsOptions {
  readonly visitCopies?: () => VisitCopies | undefined
  readonly storage: ReceiveStorage
  readonly inventory: RetainedTaskInventory
  readonly execution: ExecutionState
  readonly workspace: WorkspaceTask
  readonly windowPort: BrowserOutputWindow
  readonly opfsEnv?: OPFSEnvironment
  readonly outputTrace?: OutputTraceSource
  readonly signal: AbortSignal
  readonly currentJoinedShare: () => JoinedBrowserShare | undefined
  readonly connectionBlock: () => TerminalConnectionBlock | null
  readonly isDisposed: () => boolean
  readonly publish: () => void
  readonly closeUnactivated: (session: OutputSessionHandle) => Promise<void>
  readonly runSession: (input: SessionRunInput) => Promise<void>
  readonly refreshStorageEstimate: () => void
  readonly dispatchAsyncError: (error: unknown, custom?: (error: unknown) => void) => void
}

/**
 * Executes retained-task commands under `ExecutionState` ownership:
 * - `continue` claims the exclusive transfer slot and transitions it into `running`.
 * - `save` / `save-partial` / `discard` / `forget` claim the orthogonal local-action slot
 *   so users can manage other retained records while a transfer is active.
 */
export class RetainedTaskActions {
  readonly #options: RetainedTaskActionsOptions

  constructor(options: RetainedTaskActionsOptions) {
    this.#options = options
  }

  async discardCopies(copies: readonly BrowserCopy[], databaseName?: string): Promise<void> {
    if (!copies.length) return
    // The old storage owner has drained and released its task locks. Cleanup
    // must not inherit the aborted signal or require a new share connection.
    const store = await ReceiveStore.open(databaseName, safeIndexedDB(this.#options.windowPort))
    const env = retainedTaskEnvironment(store, this.#envPorts())
    let failed = false
    try {
      for (const copy of copies) {
        try {
          await discardVisitCopy(env, copy)
        } catch (error) {
          failed = true
          emitOutputTrace(env.outputTrace, 'cleanup', {
            task_id: copy.taskId, share_instance_id: copy.shareInstance,
            transition: 'visit_copy_failed', error_class: classifyNativeError(error),
          })
        }
      }
    } finally {
      store.close()
    }
    if (failed) throw new Error('Could not remove all selected browser copies')
  }

  retireShare(share: StoppedShare): Promise<void> {
    return this.#options.storage.run(async access => {
      const store = await access.openStoreOptional()
      if (this.#options.isDisposed()) return
      if (store === undefined) {
        emitOutputTrace(this.#options.outputTrace, 'cleanup', {
          share_instance_id: share.descriptor?.shareInstanceId, evidence: share.evidence, transition: 'store_unavailable',
        })
        return
      }
      const env = retainedTaskEnvironment(store, this.#envPorts(), this.#options.signal)
      await retireStoppedShare(env, share, record => {
        this.#options.inventory.upsertRecord(record)
        this.#options.workspace.reconcileFromRetained(retainedSnapshot(record, false))
        if (record.backend === 'opfs') this.#options.refreshStorageEstimate()
        this.#options.publish()
      })
    }).catch((error: unknown) => {
      emitOutputTrace(this.#options.outputTrace, 'cleanup', {
        share_instance_id: share.descriptor?.shareInstanceId, evidence: share.evidence,
        transition: 'scan_failed', error_class: classifyNativeError(error),
      })
    })
  }

  runContinue(
    taskId: string,
    callbacks?: RetainedActionCallbacks,
  ): Promise<void> {
    if (this.#options.isDisposed()) return Promise.resolve()
    const token = this.#options.execution.claimResuming(taskId)
    if (token === null) return Promise.resolve()
    this.#options.publish()
    return this.#options.storage.run(access => this.#executeContinue(access, token, taskId, callbacks)).then(() => undefined)
  }

  runLocalAction(
    taskId: string,
    action: RetainedLocalCommand,
    callbacks?: RetainedActionCallbacks,
  ): Promise<void> {
    if (this.#options.isDisposed()) return Promise.resolve()
    const token = this.#options.execution.claimLocalAction(taskId, action)
    if (token === null) return Promise.resolve()
    this.#options.publish()
    return this.#options.storage.run(access => this.#executeLocal(access, token, taskId, action, callbacks)).then(() => undefined)
  }

  async prepareSafeNameRestore(
    taskId: string,
    platform: RestorePlatform,
  ): Promise<SafeNameRestorePrepared> {
    if (this.#options.isDisposed()) throw new DOMException('Receiver closed', 'AbortError')
    const result = await this.#options.storage.run(async access => {
      await access.waitForTaskWrites(taskId)
      const store = await access.requireStore()
      const plan = await loadFSARestorePlan(store, taskId, platform)
      return Object.freeze({ plan, inlineCommand: formatInlineRestoreCommand(plan, platform) })
    })
    if (result === undefined) throw new DOMException('Receiver closed', 'AbortError')
    return result
  }

  async exportSafeNameRestoreArtifact(
    taskId: string,
    platform: RestorePlatform,
  ): Promise<SafeNameRestoreExportResult> {
    if (this.#options.isDisposed()) throw new DOMException('Receiver closed', 'AbortError')
    const token = this.#options.execution.claimLocalAction(taskId, 'export-restore')
    if (token === null) throw new ReceiveBlockedError('busy')
    this.#options.publish()
    try {
      const result = await this.#options.storage.run(async access => {
        await access.waitForTaskWrites(taskId)
        const store = await access.requireStore()
        const diagnostics = {
          backend: 'file_system_access' as const,
          ...(this.#options.outputTrace === undefined ? {} : { trace: this.#options.outputTrace }),
        }
        return writeFSARestoreArtifact(
          store, taskId, platform, this.#options.windowPort.navigator?.locks, diagnostics, this.#options.signal,
        )
      })
      if (result === undefined) throw new DOMException('Receiver closed', 'AbortError')
      return result
    } catch (error) {
      if (error instanceof TaskBusyError) {
        emitOutputTrace(this.#options.outputTrace, 'publication', {
          backend: 'file_system_access', task_id: taskId, operation: 'safe_name_restore_export', transition: 'busy',
        })
        throw new ReceiveBlockedError('activeInAnotherTab')
      }
      throw error
    } finally {
      this.#options.execution.releaseLocalIfOwned(token)
      if (!this.#options.isDisposed()) this.#options.publish()
    }
  }

  async #executeContinue(
    access: ReceiveStoreAccess,
    token: symbol,
    taskId: string,
    callbacks: RetainedActionCallbacks | undefined,
  ): Promise<void> {
    try {
      const store = (await access.openStoreOptional()) ?? (await access.requireStore())
      if (this.#options.isDisposed() || !this.#options.execution.ownsTransfer(token)) return
      const prePromptBlock = this.#options.connectionBlock()
      if (prePromptBlock !== null) throw new ReceiveBlockedError(prePromptBlock)
      const env = retainedTaskEnvironment(store, this.#envPorts(), this.#options.signal)
      const { joined, task, session } = await reopenRetainedTask(env, taskId, this.#options.currentJoinedShare)
      if (this.#options.isDisposed() || !this.#options.execution.ownsTransfer(token)) {
        await this.#options.closeUnactivated(session)
        return
      }
      // Re-check terminal connection state after the async reopen/permission prompt
      // so a share that ended mid-prompt rolls back and reports the structured block reason.
      const postPromptBlock = this.#options.connectionBlock()
      if (postPromptBlock !== null) {
        await this.#options.closeUnactivated(session)
        throw new ReceiveBlockedError(postPromptBlock)
      }
      let sessionInput: SessionRunInput
      try {
        const selection = policyFromSelectionSpec(task.selection)
        if (this.#options.outputTrace?.current && task.selection.rules.length > 0) {
          const targets = task.selection.rules.filter(rule => rule.selected)
          emitOutputTrace(this.#options.outputTrace, 'continuation', {
            task_id: taskId, backend: diagnosticBackendName(task.backend), transition: 'selection_restored',
            selected_targets: targets.length,
            hinted_targets: targets.filter(rule => selection.parentAncestryHint(rule.id) !== undefined).length,
          })
        }
        sessionInput = {
          transferToken: token,
          joined,
          session,
          selection,
          activeSelectionKey: task.selectionKey,
          rootPath: artifactRootPath(task.artifact),
          discoveryPathHints: discoveryPathHintsForArtifact(selection, task.artifact),
          singleFileId: task.artifact.singleFileId ?? null,
          isZipArchive: task.artifact.kind === 'zip-archive',
          display: task.display ?? null,
          initialLifecycle: task.lifecycle,
          callbacks: {
            ...(callbacks?.onActivated === undefined ? {} : { onActivated: callbacks.onActivated }),
            ...(callbacks?.onError === undefined ? {} : { onAsyncError: callbacks.onError }),
          },
        }
      } catch (error) {
        await this.#options.closeUnactivated(session)
        throw error
      }
      await this.#options.runSession(sessionInput)
    } catch (error) {
      await this.#handleContinueError(token, taskId, error, callbacks)
    }
  }

  async #executeLocal(
    access: ReceiveStoreAccess,
    token: symbol,
    taskId: string,
    action: RetainedLocalCommand,
    callbacks: RetainedActionCallbacks | undefined,
  ): Promise<void> {
    try {
      await access.waitForTaskWrites(taskId)
      if (this.#options.isDisposed() || !this.#options.execution.ownsLocalAction(token)) return
      let store = await access.openStoreOptional()
      if (this.#options.isDisposed() || !this.#options.execution.ownsLocalAction(token)) return
      if (store === undefined) {
        if (this.#isEphemeralPortableForgetTarget(taskId, action)) {
          this.#clearEphemeralPortableTask(token, taskId)
          return
        }
        store = await access.requireStore()
        if (this.#options.isDisposed() || !this.#options.execution.ownsLocalAction(token)) return
      }
      const env = retainedTaskEnvironment(store, this.#envPorts(), this.#options.signal)
      const outcome = await executeRetainedTaskAction(env, taskId, action)
      if (this.#options.isDisposed()) return
      this.#applyLocalOutcome(token, taskId, action, outcome.updated, callbacks)
      this.#options.refreshStorageEstimate()
      await this.#options.inventory.refreshAll()
    } catch (error) {
      await this.#handleLocalError(token, taskId, action, error, callbacks)
    }
  }

  #applyLocalOutcome(
    token: symbol,
    taskId: string,
    action: RetainedLocalCommand,
    updated: Awaited<ReturnType<typeof executeRetainedTaskAction>>['updated'],
    callbacks: RetainedActionCallbacks | undefined,
  ): void {
    const removing = action === 'forget' || action === 'discard'
    if (removing) {
      this.#options.visitCopies?.()?.forget(taskId)
      this.#options.inventory.removeTask(taskId)
    } else if (updated !== undefined) this.#options.inventory.upsertRecord(updated)

    // Release slot and publish before invoking callbacks so subscribers observe idle pending state.
    this.#options.execution.releaseLocalIfOwned(token)
    if (this.#options.workspace.taskId === taskId) {
      if (removing) {
        this.#clearRemovedWorkspaceTask(taskId)
      } else if (updated !== undefined) {
        this.#options.workspace.applyUpdatedLifecycle(updated.lifecycle)
      }
    }
    this.#options.publish()

    if (action === 'save') {
      try { callbacks?.onCompleted?.() } catch { /* Callback failure cannot break retained refresh. */ }
    }
  }

  async #handleContinueError(
    token: symbol,
    taskId: string,
    error: unknown,
    callbacks: RetainedActionCallbacks | undefined,
  ): Promise<void> {
    if (this.#options.isDisposed()) return
    this.#options.execution.releaseTransferIfOwned(token)
    if (isNotFoundError(error)) this.#options.inventory.removeTask(taskId)
    if (isQuotaExceededError(error)) this.#options.refreshStorageEstimate()
    this.#options.publish()
    await this.#options.inventory.refreshAll()
    const mapped = error instanceof TaskBusyError ? new ReceiveBlockedError('activeInAnotherTab') : error
    this.#options.dispatchAsyncError(mapped, callbacks?.onError)
  }

  async #handleLocalError(
    token: symbol,
    taskId: string,
    action: RetainedLocalCommand,
    error: unknown,
    callbacks: RetainedActionCallbacks | undefined,
  ): Promise<void> {
    if (this.#options.isDisposed()) return
    if (isNotFoundError(error) && this.#isEphemeralPortableForgetTarget(taskId, action)) {
      this.#clearEphemeralPortableTask(token, taskId)
      return
    }
    this.#options.execution.releaseLocalIfOwned(token)
    const notFound = isNotFoundError(error)
    if (notFound) this.#options.inventory.removeTask(taskId)
    this.#options.publish()
    if (notFound || isPermissionDeniedError(error) || error instanceof TaskBusyError) {
      await this.#options.inventory.refreshAll()
    }
    const mapped = error instanceof TaskBusyError ? new ReceiveBlockedError('activeInAnotherTab') : error
    this.#options.dispatchAsyncError(mapped, callbacks?.onError)
  }

  #isEphemeralPortableForgetTarget(taskId: string, action: RetainedLocalCommand): boolean {
    if (action !== 'forget') return false
    if (this.#options.workspace.taskId === taskId && this.#options.workspace.backend === 'portable') {
      return true
    }
    return this.#options.inventory.tasks.some(
      task => task.taskId === taskId && task.backend === 'portable',
    )
  }

  #clearEphemeralPortableTask(token: symbol, taskId: string): void {
    this.#options.inventory.removeTask(taskId)
    this.#options.execution.releaseLocalIfOwned(token)
    this.#clearRemovedWorkspaceTask(taskId)
    this.#options.publish()
  }

  #clearRemovedWorkspaceTask(taskId: string): void {
    // Removing a persisted/ephemeral record must drop its workspace projection even when another
    // download is in pre-activation (`waiting-picker` / `opening`), without touching an active
    // transfer on the same task id or the unrelated transfer slot itself.
    if (
      this.#options.workspace.taskId === taskId &&
      this.#options.execution.activeTransferTaskId !== taskId
    ) {
      this.#options.workspace.clear()
    }
  }

  #envPorts() {
    return {
      windowPort: this.#options.windowPort,
      ...(this.#options.opfsEnv === undefined ? {} : { opfsEnv: this.#options.opfsEnv }),
      ...(this.#options.outputTrace === undefined ? {} : { outputTrace: this.#options.outputTrace }),
    }
  }
}

function isNotFoundError(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'NotFoundError'
}
