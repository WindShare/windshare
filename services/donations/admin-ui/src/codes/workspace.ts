import type { BatchInput, CodeBatch, CodePage, CreatedCodes, RevokeTarget } from '../../../src/model'
import { formatApiError, type ApiFailure, type ApiResult } from '../api'
import { renderNotice, renderReadError } from '../chrome'
import { h } from '../dom'
import { getCopy, type Locale } from '../locales'
import type { CodeApi } from './api'
import { codeCopy } from './copy'
import { generationForm } from './form'
import { openRevokeDialog, type RevokeRequest } from './revoke-dialog'
import { batchList, generatedCodes, type BatchDetails, type BatchLoadState, type GeneratedCodesView } from './view'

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
  readonly element = h('div', { className: 'view' })
  private readonly session = new AbortController()
  private readonly api: CodeApi
  private readonly notify: () => void
  private readonly heading: HTMLElement
  private readonly formHeading: HTMLElement
  private readonly topSlot = h('div', { className: 'code-slot' })
  private readonly noticeSlot = h('div', { className: 'code-slot' })
  private readonly listSlot = h('div', { className: 'code-slot' })
  private readonly form: ReturnType<typeof generationForm>
  private readonly formPanel: HTMLElement
  private locale: Locale
  private batches: CodePage<CodeBatch> = { items: [], nextCursor: null }
  private details: BatchDetails | null = null
  private generatedPanel: ActiveGeneratedPanel | null = null
  private loadState: BatchLoadState = 'idle'
  private loadError: ApiFailure | null = null
  private actionError: WorkspaceError | null = null
  private activeDialog: HTMLDialogElement | null = null
  private beforeUnloadAttached = false
  private lastChromeBusy = false
  private lastChromeRefreshing = false
  busy = false
  refreshing = false

  private readonly handleBeforeUnload = (event: BeforeUnloadEvent): void => {
    if (!this.hasUnsavedCodes()) return
    event.preventDefault()
  }

  constructor(api: CodeApi, locale: Locale, notify: () => void) {
    this.api = api
    this.locale = locale
    this.notify = notify
    const initialCopy = codeCopy(locale)
    this.heading = h('h1', null, initialCopy.title)
    this.formHeading = h('h2', null, initialCopy.newBatch)
    this.form = generationForm(initialCopy, input => this.generate(input))
    this.formPanel = h('section', { className: 'code-panel' }, this.formHeading, this.form.form)
    this.topSlot.replaceChildren(this.formPanel)
    this.noticeSlot.hidden = true
    this.element.replaceChildren(
      h('div', { className: 'page-title' }, this.heading),
      this.topSlot,
      this.noticeSlot,
      this.listSlot,
    )
  }

  setLocale(locale: Locale): void {
    if (locale === this.locale) return
    const nextCopy = codeCopy(locale)
    this.heading.textContent = nextCopy.title
    this.formHeading.textContent = nextCopy.newBatch
    this.form.localize(nextCopy)
    this.generatedPanel?.view.localize(nextCopy)
    this.locale = locale
    this.render()
  }

  onEnter(): void {
    if (this.loadState === 'idle') {
      this.refresh()
      return
    }
    // Retry a previously failed initial load on tab re-entry, unless unsaved one-time plaintext
    // codes are currently displayed where an automatic GET /batches could race with a 401 expiry.
    if (this.loadState === 'failed' && !this.hasUnsavedCodes()) {
      this.refresh()
    }
  }

  dispose(): void {
    this.session.abort()
    this.closeActiveDialog()
    this.generatedPanel = null
    this.busy = false
    this.refreshing = false
    this.syncBeforeUnload()
    this.element.replaceChildren()
  }

  private closeActiveDialog(): void {
    this.activeDialog?.close()
    this.activeDialog?.remove()
    this.activeDialog = null
  }

  hasUnsavedCodes(): boolean {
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
  private readAction<T>(res: ApiResult<T> | null): T | null {
    if (this.session.signal.aborted || !res) return null
    if (res.ok) return res.data
    this.actionError = { failure: res, checkBatches: false }
    return null
  }

  private async run(work: () => Promise<void>, isRefresh = false): Promise<void> {
    if (this.busy || this.session.signal.aborted) return
    this.busy = true
    this.refreshing = isRefresh
    this.actionError = null
    if (isRefresh) {
      this.loadError = null
      if (this.loadState !== 'loaded') this.loadState = 'loading'
    } else if (this.loadState === 'loaded') {
      this.loadError = null
    }
    this.render()
    try {
      await work()
    } finally {
      this.busy = false
      this.refreshing = false
      if (!this.session.signal.aborted) this.render()
    }
  }

  private async load(after: string | null): Promise<void> {
    const res = await this.api.batches(after, this.session.signal)
    if (this.session.signal.aborted || !res) return
    if (!res.ok) {
      if (after === null) {
        this.loadError = res
        if (this.loadState !== 'loaded') this.loadState = 'failed'
      } else {
        this.actionError = { failure: res, checkBatches: false }
      }
      return
    }
    if (after !== null) res.data.items.unshift(...this.batches.items)
    else this.details = null
    this.batches = res.data
    this.loadState = 'loaded'
    this.loadError = null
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
      this.loadState = 'loaded'
      this.loadError = null
    } finally {
      window.clearTimeout(timer)
      this.session.signal.removeEventListener('abort', abort)
    }
  }

  refresh(): void {
    void this.run(() => this.load(null), true)
  }

  private loadDetails(id: string, after: string | null): void {
    void this.run(async () => {
      const page = this.readAction(await this.api.codes(id, after, this.session.signal))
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
        this.form.resetBatchMetadata()
        this.showGenerated(res.data)
        // Prepend the committed batch from the 201 response directly instead of issuing a
        // follow-up GET /batches, avoiding both a 401 session-expiry race that would tear
        // down the one-time plaintext panel and unnecessary resets of expanded/paged state.
        this.batches = {
          items: [res.data.batch, ...this.batches.items],
          nextCursor: this.batches.nextCursor,
        }
        return
      }
      const uncertain = isUncertainMutationFailure(res)
      this.actionError = { failure: res, checkBatches: uncertain }
      if (uncertain) {
        this.render()
        await this.refreshBatchesQuietly()
      }
    })
  }

  private revoke(request: RevokeRequest): void {
    if (this.busy || this.session.signal.aborted) return
    this.closeActiveDialog()
    this.activeDialog = openRevokeDialog({
      request,
      copy: codeCopy(this.locale),
      t: getCopy(this.locale),
      onConfirm: () => this.performRevoke(request),
      onClose: () => {
        this.activeDialog = null
      },
    })
  }

  private async performRevoke(request: RevokeRequest): Promise<string | null> {
    const target: RevokeTarget =
      request.kind === 'batch' ? { batch_id: request.batch.id } : { code_id: request.code.id }
    let errorMessage: string | null = null
    await this.run(async () => {
      const res = await this.api.revoke(target, this.session.signal)
      if (this.session.signal.aborted || !res) return
      if (!res.ok) {
        errorMessage = this.formatFailure(res)
        return
      }
      const item =
        request.kind === 'batch'
          ? this.batches.items.find(b => b.id === request.batch.id)
          : this.details?.page.items.find(c => c.id === request.code.id)
      if (item) item.revoked = true
    })
    return errorMessage
  }

  private formatFailure(failure: ApiFailure): string {
    const t = codeCopy(this.locale)
    return failure.error === 'invalid_batch'
      ? t.invalidBatch
      : formatApiError(failure, getCopy(this.locale))
  }

  private formatActionError(entry: WorkspaceError): string {
    const t = codeCopy(this.locale)
    const base = this.formatFailure(entry.failure)
    if (!entry.checkBatches) return base
    return `${base}${this.locale === 'en' ? ' ' : ''}${t.checkBatchesBeforeRetry}`
  }

  private renderNoticeBanner(): HTMLElement | null {
    const catalog = getCopy(this.locale)
    if (this.actionError !== null) {
      const entry = this.actionError
      return renderNotice(
        { kind: 'error', format: () => this.formatActionError(entry) },
        catalog,
        () => {
          this.actionError = null
          this.render()
        },
      )
    }
    // Empty failed lists render loadError inline via emptyListState; once rows exist (e.g.
    // a newly generated batch prepended after an initial load failure) or the list was already
    // loaded, surface loadError in the banner so Retry stays reachable without duplicate alerts.
    if ((this.loadState === 'loaded' || this.batches.items.length > 0) && this.loadError !== null) {
      const failure = this.loadError
      return renderReadError(() => this.formatFailure(failure), catalog, () => this.refresh())
    }
    return null
  }

  private notifyChromeIfChanged(): void {
    if (this.busy === this.lastChromeBusy && this.refreshing === this.lastChromeRefreshing) return
    this.lastChromeBusy = this.busy
    this.lastChromeRefreshing = this.refreshing
    this.notify()
  }

  private render(): void {
    this.form.button.disabled = this.busy
    const notice = this.renderNoticeBanner()
    this.noticeSlot.replaceChildren(...(notice ? [notice] : []))
    this.noticeSlot.hidden = notice === null

    // Keep topSlot untouched across renders so batch refreshes never wipe selections or copy status.
    this.listSlot.replaceChildren(
      batchList({
        busy: this.busy,
        locale: this.locale,
        batches: this.batches,
        loadState: this.loadState,
        loadError: this.loadError === null ? null : this.formatFailure(this.loadError),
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
        retry: () => this.refresh(),
        revoke: request => this.revoke(request),
      }),
    )
    this.notifyChromeIfChanged()
  }
}
