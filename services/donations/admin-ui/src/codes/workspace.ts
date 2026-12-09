import { renderNotice, renderReadError } from '../chrome'
import { h } from '../dom'
import { getCopy, type Locale } from '../locales'
import type { CodeApi } from './api'
import { CodesController } from './controller'
import { codeCopy } from './copy'
import type { DeliveredCodes } from './delivered-codes'
import { generationForm } from './form'
import { openRevokeDialog } from './revoke-dialog'
import { batchList, type GeneratedCodesView } from './view'

export interface CodesWorkspaceCallbacks {
  readonly onChromeChange: () => void
  readonly onGenerateSettled: () => void
}

export class CodesWorkspace {
  readonly element = h('div', { className: 'view' })
  private readonly delivered: DeliveredCodes<GeneratedCodesView>
  private readonly controller: CodesController<GeneratedCodesView>
  private readonly heading: HTMLElement
  private readonly formHeading: HTMLElement
  private readonly topSlot = h('div', { className: 'code-slot' })
  private readonly noticeSlot = h('div', { className: 'code-slot' })
  private readonly listSlot = h('div', { className: 'code-slot' })
  private readonly form: ReturnType<typeof generationForm>
  private readonly formPanel: HTMLElement

  constructor(
    api: CodeApi,
    locale: Locale,
    delivered: DeliveredCodes<GeneratedCodesView>,
    callbacks: CodesWorkspaceCallbacks,
  ) {
    this.delivered = delivered
    const initialCopy = codeCopy(locale)
    this.heading = h('h1', null, initialCopy.title)
    this.formHeading = h('h2', null, initialCopy.newBatch)
    this.form = generationForm(initialCopy, input => this.controller.generate(input))
    this.formPanel = h('section', { className: 'code-panel' }, this.formHeading, this.form.form)
    this.controller = new CodesController({
      api,
      locale,
      delivered,
      openRevokeDialog: launch =>
        openRevokeDialog({
          request: launch.request,
          copy: codeCopy(this.controller.locale),
          t: getCopy(this.controller.locale),
          onConfirm: launch.onConfirm,
          onClose: launch.onClose,
        }),
      onStateChange: () => this.render(),
      onChromeChange: callbacks.onChromeChange,
      onBatchCreated: () => this.form.resetBatchMetadata(),
      onGenerateSettled: callbacks.onGenerateSettled,
    })
    this.syncTopSlot()
    this.noticeSlot.hidden = true
    this.element.replaceChildren(
      h('div', { className: 'page-title' }, this.heading),
      this.topSlot,
      this.noticeSlot,
      this.listSlot,
    )
  }

  get busy(): boolean {
    return this.controller.busy
  }

  get refreshing(): boolean {
    return this.controller.refreshing
  }

  get generating(): boolean {
    return this.controller.generating
  }

  setLocale(locale: Locale): void {
    if (locale === this.controller.locale) return
    const nextCopy = codeCopy(locale)
    this.heading.textContent = nextCopy.title
    this.formHeading.textContent = nextCopy.newBatch
    this.form.localize(nextCopy)
    this.controller.setLocale(locale)
  }

  onEnter(): void {
    this.controller.onEnter()
  }

  onLeave(): void {
    this.controller.onLeave()
  }

  refresh(): void {
    this.controller.refresh()
  }

  syncTopSlot(): void {
    const panel = this.delivered.workspaceView()?.element ?? null
    const target = panel ?? this.formPanel
    if (this.topSlot.firstElementChild !== target) {
      this.topSlot.replaceChildren(target)
    }
  }

  cancelSession(): void {
    this.controller.cancelSession()
  }

  dispose(): void {
    this.controller.dispose()
    this.element.replaceChildren()
  }

  private renderNoticeBanner(): HTMLElement | null {
    const catalog = getCopy(this.controller.locale)
    if (this.controller.actionError !== null) {
      const entry = this.controller.actionError
      return renderNotice(
        { kind: 'error', format: () => this.controller.formatActionError(entry) },
        catalog,
        () => this.controller.dismissActionError(),
      )
    }
    // Empty failed lists render loadError inline via emptyListState; once rows exist (e.g.
    // a newly generated batch prepended after an initial load failure) or the list was already
    // loaded, surface loadError in the banner so Retry stays reachable without duplicate alerts.
    if (
      (this.controller.loadState === 'loaded' || this.controller.batches.items.length > 0) &&
      this.controller.loadError !== null
    ) {
      const failure = this.controller.loadError
      return renderReadError(() => this.controller.formatFailure(failure), catalog, () => this.controller.refresh())
    }
    return null
  }

  private render(): void {
    this.form.button.disabled = this.controller.busy
    const notice = this.renderNoticeBanner()
    this.noticeSlot.replaceChildren(...(notice ? [notice] : []))
    this.noticeSlot.hidden = notice === null

    // Keep topSlot untouched across renders so batch refreshes never wipe selections or copy status.
    this.listSlot.replaceChildren(
      batchList({
        busy: this.controller.busy,
        locale: this.controller.locale,
        batches: this.controller.batches,
        loadState: this.controller.loadState,
        loadError:
          this.controller.loadError === null ? null : this.controller.formatFailure(this.controller.loadError),
        details: this.controller.details,
        toggle: id => this.controller.toggleDetails(id),
        moreBatches: () => this.controller.loadMoreBatches(),
        moreCodes: () => this.controller.loadMoreCodes(),
        retry: () => this.controller.refresh(),
        revoke: request => this.controller.openRevoke(request),
      }),
    )
  }
}
