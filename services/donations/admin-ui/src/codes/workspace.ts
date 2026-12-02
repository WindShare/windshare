import type { BatchInput, CodeBatch, CodePage, CreatedCodes, RevokeTarget } from '../../../src/model'
import { formatApiError, type ApiFailure, type ApiResult } from '../api'
import { renderNotice } from '../chrome'
import { h } from '../dom'
import { getCopy, type Locale } from '../locales'
import type { CodeApi } from './api'
import { codeCopy } from './copy'
import { generationForm } from './form'
import { batchList, generatedCodes, type BatchDetails } from './view'

export class CodesWorkspace {
  readonly element = h('div', { className: 'stack' })
  private readonly session = new AbortController()
  private readonly api: CodeApi
  private readonly notify: () => void
  private locale: Locale
  private batches: CodePage<CodeBatch> = { items: [], nextCursor: null }
  private details: BatchDetails | null = null
  private generated: CreatedCodes | null = null
  private error: ApiFailure | null = null
  private readonly form: ReturnType<typeof generationForm>
  private loaded = false
  busy = false

  constructor(api: CodeApi, locale: Locale, notify: () => void) {
    this.api = api
    this.locale = locale
    this.notify = notify
    this.form = generationForm(codeCopy(locale), input => this.generate(input))
  }

  show(locale: Locale): void {
    if (locale !== this.locale) {
      this.form.localize(codeCopy(locale))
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
    this.generated = null
    this.element.replaceChildren()
  }

  // A response arriving after logout must never repopulate a future session's plaintext panel.
  private read<T>(res: ApiResult<T> | null): T | null {
    if (this.session.signal.aborted || !res) return null
    if (res.ok) return res.data
    this.error = res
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
    if (this.generated) return
    void this.run(async () => {
      this.generated = this.read(await this.api.generate(input, this.session.signal))
      if (this.generated) {
        this.render()
        await this.load(null)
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

  private render(): void {
    const t = codeCopy(this.locale)
    this.form.button.disabled = this.busy
    const form = this.generated
      ? generatedCodes(this.generated, t, () => {
          this.generated = null
          this.render()
        })
      : h('section', { className: 'code-panel' }, h('h2', null, 'SuperShare'), this.form.form)
    const list = batchList({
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
    })
    const failure = this.error
    const notice =
      failure &&
      renderNotice(
        {
          kind: 'error',
          format: copy => (failure.error === 'invalid_batch' ? t.invalidBatch : formatApiError(failure, copy)),
        },
        getCopy(this.locale),
      )
    this.element.replaceChildren(form, ...(notice ? [notice] : []), list)
    this.notify()
  }
}
