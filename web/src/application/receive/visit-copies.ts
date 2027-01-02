import type { ReceiveTaskRecord } from '../../output/store/types'

export interface BrowserCopy {
  readonly taskId: string
  readonly shareInstance: string
  readonly objectName: string
  readonly fileName: string
}

/** A visit owns newly created copies only. Resuming an older download never transfers ownership. */
export class VisitCopies {
  readonly #created = new Map<string, BrowserCopy>()

  remember(task: ReceiveTaskRecord): void {
    if (task.backend !== 'opfs' || task.target.kind !== 'opfs') return
    const { taskId, shareInstance, target: { objectName, fileName } } = task
    this.#created.set(taskId, Object.freeze({ taskId, shareInstance, objectName, fileName }))
  }

  list(): readonly BrowserCopy[] {
    return Array.from(this.#created.values())
  }

  forget(taskId: string): void {
    this.#created.delete(taskId)
  }

  selected(ids: ReadonlySet<string>): readonly BrowserCopy[] {
    return this.list().filter(copy => ids.has(copy.taskId))
  }
}
