import type { BatchInput, CodeBatch, CodePage, CreatedCodes, RevokeTarget } from '../../../src/model'
import { formatApiError, type ApiFailure, type ApiResult } from '../api'
import { renderNotice } from '../chrome'
import { h } from '../dom'
import { getCopy, type Locale } from '../locales'
import type { CodeApi } from './api'
import { codeCopy } from './copy'
import { generationForm } from './form'
import { batchList, generatedCodes, type BatchDetails, type GeneratedCodesView } from './view'

const HTTP_SERVER_ERROR_MIN = 500
const QUIET_REFRESH_TIMEOUT_MS = 4000

interface WorkspaceError {
  readonly failure: ApiFailure
  readonly checkBatches: boolean
}

interface ActiveGeneratedPanel {
  readonly view: GeneratedCodesView
  saved: boolean
}

function isUncertainMutationFailure(failure: ApiFailure): boolean {
  return failure.status === 0 || failure.status >= HTTP_SERVER_ERROR_MIN || failure.error === 'invalid_response'
}

export class CodesWorkspace {
  readonly element = h('div', { className: 'stack' })
  private readonly session = new AbortController()
  private readonly api: CodeApi
  private readonly notify: () => void
  private readonly topSlot = h('div', { className: 'code-slot' })
  private readonly noticeSlot = h('div', { className: 'code-slot' })
  private readonly listSlot = h('div', { className: 'code-slot' })
  private readonly form: ReturnType<typeof generationForm>
  private readonly formPanel: HTMLElement
  private locale: Locale
  private batches: CodePage<CodeBatch> = { items: [], nextCursor: null }
  private details: BatchDetails | null = null
  private generatedPanel: ActiveGeneratedPanel | null = null
  private error: WorkspaceError | null = null
  private beforeUnloadAttached = false
  private loaded = false
  busy = false

  private readonly handleBeforeUnload = (event: BeforeUnloadEvent): void => {
    if (!this.hasUnsavedCodes()) return
    event.preventDefault()
  }

  constructor(api: CodeApi, locale: Locale, notify: () => void) {
    this.api = api
    this.locale = locale
    this.notify = notify
    this.form = generationForm(codeCopy(locale), input => this.generate(input))
    this.formPanel = h('section', { className: 'code-panel' }, h('h2', null, 'SuperShare'), this.form.form)
    this.topSlot.replaceChildren(this.formPanel)
    this.noticeSlot.hidden = true
    this.element.replaceChildren(this.topSlot, this.noticeSlot, this.listSlot)
  }

  show(locale: Locale): void {
    if (locale !== this.locale) {
      const nextCopy = codeCopy(locale)
      this.form.localize(nextCopy)
      this.generatedPanel?.view.localize(nextCopy)
      this.locale = locale
      this.render()
    }
    if (!this.loaded) {
      this.loaded = true
      this.refresh()
    }
  }

  dispose(): void {
    this.session.abort()
    this.generatedPanel = null
    this.syncBeforeUnload()
    this.element.replaceChildren()
  }

  private hasUnsavedCodes(): boolean {
    return this.generatedPanel !== null && !this.generatedPanel.saved
  }

  // Only block tab close/refresh while one-time plaintext codes have not been saved yet,
  // so operators who copied or downloaded can close the tab without a spurious prompt.
  private syncBeforeUnload(): void {
    const shouldAttach = this.hasUnsavedCodes()
    if (shouldAttach === this.beforeUnloadAttached) return
    if (shouldAttach) {
      window.addEventListener('beforeunload', this.handleBeforeUnload)
    } else {
      window.removeEventListener('beforeunload', this.handleBeforeUnload)
    }
    this.beforeUnloadAttached = shouldAttach
  }

  private showGenerated(result: CreatedCodes): void {
    const panel: ActiveGeneratedPanel = {
      view: generatedCodes(result, codeCopy(this.locale), {
        onSaved: () => {
          if (this.generatedPanel !== panel || panel.saved) return
          panel.saved = true
          this.syncBeforeUnload()
        },
        onDone: () => this.dismissGenerated(),
      }),
      saved: false,
    }
    this.generatedPanel = panel
    this.topSlot.replaceChildren(panel.view.element)
    this.syncBeforeUnload()
  }

  private dismissGenerated(): void {
    if (this.generatedPanel === null) return
    if (!this.generatedPanel.saved && !window.confirm(codeCopy(this.locale).confirmDiscard)) {
      return
    }
    this.generatedPanel = null
    this.syncBeforeUnload()
    this.topSlot.replaceChildren(this.formPanel)
  }

  // A response arriving after logout must never repopulate a future session's plaintext panel.
  private read<T>(res: ApiResult<T> | null): T | null {
    if (this.session.signal.aborted || !res) return null
    if (res.ok) return res.data
    this.error = { failure: res, checkBatches: false }
    return null
  }

  private async run(work: () => Promise<void>): Promise<void> {
    if (this.busy || this.session.signal.aborted) return
    this.busy = true
    this.error = null
    this.render()
    try {
      await work()
    } finally {
      this.busy = false
      if (!this.session.signal.aborted) this.render()
    }
  }

  private async load(after: string | null): Promise<void> {
    const page = this.read(await this.api.batches(after, this.session.signal))
    if (!page) return
    if (after !== null) page.items.unshift(...this.batches.items)
    else this.details = null
    this.batches = page
  }

  // After an uncertain generate failure (dropped response / 5xx / truncated JSON), try a bounded
  // refresh without overwriting the primary error so the admin can spot an already-committed batch.
  private async refreshBatchesQuietly(): Promise<void> {
    const controller = new AbortController()
    const abort = (): void => controller.abort()
    this.session.signal.addEventListener('abort', abort, { once: true })
    const timer = window.setTimeout(abort, QUIET_REFRESH_TIMEOUT_MS)
    try {
      const res = await this.api.batches(null, controller.signal)
      if (this.session.signal.aborted || !res || !res.ok) return
      this.details = null
      this.batches = res.data
    } finally {
      window.clearTimeout(timer)
      this.session.signal.removeEventListener('abort', abort)
    }
  }

  refresh(): void {
    void this.run(() => this.load(null))
  }

  private loadDetails(id: string, after: string | null): void {
    void this.run(async () => {
      const page = this.read(await this.api.codes(id, after, this.session.signal))
      if (!page) return
      if (after !== null && this.details?.batchId === id) page.items.unshift(...this.details.page.items)
      this.details = { batchId: id, page }
    })
  }

  private generate(input: BatchInput): void {
    if (this.generatedPanel !== null) return
    void this.run(async () => {
      const res = await this.api.generate(input, this.session.signal)
      if (this.session.signal.aborted || !res) return
      if (res.ok) {
        this.showGenerated(res.data)
        await this.load(null)
        return
      }
      const uncertain = isUncertainMutationFailure(res)
      this.error = { failure: res, checkBatches: uncertain }
      if (uncertain) {
        this.render()
        await this.refreshBatchesQuietly()
      }
    })
  }

  private revoke(target: RevokeTarget): void {
    const copy = codeCopy(this.locale)
    if (!window.confirm('batch_id' in target ? copy.confirmBatch : copy.confirmCode)) return
    void this.run(async () => {
      if (!this.read(await this.api.revoke(target, this.session.signal))) return
      const item =
        'batch_id' in target
          ? this.batches.items.find(b => b.id === target.batch_id)
          : this.details?.page.items.find(c => c.id === target.code_id)
      if (item) item.revoked = true
    })
  }

  private formatError(entry: WorkspaceError): string {
    const t = codeCopy(this.locale)
    const base =
      entry.failure.error === 'invalid_batch'
        ? t.invalidBatch
        : formatApiError(entry.failure, getCopy(this.locale))
    if (!entry.checkBatches) return base
    return `${base}${this.locale === 'en' ? ' ' : ''}${t.checkBatchesBeforeRetry}`
  }

  private render(): void {
    this.form.button.disabled = this.busy
    const noticeEntry = this.error
    const notice =
      noticeEntry &&
      renderNotice(
        {
          kind: 'error',
          format: () => this.formatError(noticeEntry),
        },
        getCopy(this.locale),
      )
    this.noticeSlot.replaceChildren(...(notice ? [notice] : []))
    this.noticeSlot.hidden = notice === null

    // Keep topSlot untouched across renders so batch refreshes never wipe selections or copy status.
    this.listSlot.replaceChildren(
      batchList({
        busy: this.busy,
        locale: this.locale,
        batches: this.batches,
        details: this.details,
        toggle: id => {
          if (this.details?.batchId === id) {
            this.details = null
            this.render()
          } else this.loadDetails(id, null)
        },
        moreBatches: () => void this.run(() => this.load(this.batches.nextCursor)),
        moreCodes: () => {
          if (this.details) this.loadDetails(this.details.batchId, this.details.page.nextCursor)
        },
        revoke: target => this.revoke(target),
      }),
    )
    this.notify()
  }
}
