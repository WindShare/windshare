import type { CodeBatch, CodePage, CodePreview, CreatedCodes, RevokeTarget } from '../../../src/model'
import { h } from '../dom'
import { formatDateTime } from '../format'
import type { Locale } from '../preferences'
import { codeCopy, type CodeCopy } from './copy'

export interface BatchDetails {
  batchId: string
  page: CodePage<CodePreview>
}
export interface BatchView {
  locale: Locale
  batches: CodePage<CodeBatch>
  details: BatchDetails | null
  busy: boolean
  toggle(id: string): void
  moreBatches(): void
  moreCodes(): void
  revoke(target: RevokeTarget): void
}

function action(label: string, click: () => void, disabled = false): HTMLButtonElement {
  return h('button', { className: 'secondary', attrs: { type: 'button', disabled }, on: { click } }, label)
}

function status(t: CodeCopy, b: CodeBatch): string {
  if (b.revoked) return t.revoked
  if (b.expires_at !== null && b.expires_at <= Date.now() / 1000) return t.expired
  return b.total_used_count === b.code_count * b.max_uses ? t.exhausted : t.active
}

function detailRows(t: CodeCopy, batch: CodeBatch, view: BatchView, page: CodePage<CodePreview>): HTMLElement {
  return h(
    'div',
    { className: 'code-detail' },
    ...page.items.map(c =>
      h(
        'div',
        { className: 'code-row' },
        h('small', null, '#' + c.seq),
        h('code', null, c.preview),
        h('span', null, c.used_count + ' / ' + batch.max_uses),
        c.revoked
          ? h('span', null, t.revoked)
          : action(t.revokeCode, () => view.revoke({ code_id: c.id }), view.busy || batch.revoked),
      ),
    ),
    page.nextCursor === null ? null : action(t.more, view.moreCodes, view.busy),
  )
}

function batchRow(batch: CodeBatch, view: BatchView): HTMLElement {
  const t = codeCopy(view.locale)
  const details = view.details?.batchId === batch.id ? view.details.page : null
  const expires =
    batch.expires_at === null
      ? t.noExpiry
      : t.expires + ' · ' + formatDateTime(batch.expires_at, view.locale).label
  const open = action(details ? t.collapse : t.expand, () => view.toggle(batch.id), view.busy)
  open.setAttribute('aria-expanded', String(details !== null))
  return h(
    'article',
    { className: 'code-batch' },
    h(
      'div',
      { className: 'code-batch-head' },
      h(
        'div',
        null,
        h('h3', { title: batch.id }, batch.note ?? batch.id.slice(0, 8)),
        h(
          'small',
          null,
          [t[batch.plan], formatDateTime(batch.created_at, view.locale).label, expires].join(' · '),
        ),
      ),
      h('span', { className: 'code-status' }, status(t, batch)),
    ),
    h(
      'div',
      { className: 'code-actions' },
      h('span', null, t.used + ' ' + batch.total_used_count + ' / ' + batch.code_count * batch.max_uses),
      open,
      action(t.revokeBatch, () => view.revoke({ batch_id: batch.id }), view.busy || batch.revoked),
    ),
    details && detailRows(t, batch, view, details),
  )
}

export function batchList(view: BatchView): HTMLElement {
  const t = codeCopy(view.locale)
  return h(
    'section',
    { className: 'code-panel', attrs: { 'aria-busy': String(view.busy) } },
    h('h2', null, t.batches),
    ...view.batches.items.map(batch => batchRow(batch, view)),
    view.batches.items.length === 0 && h('p', null, view.busy ? t.loading : t.empty),
    view.batches.nextCursor !== null && action(t.more, view.moreBatches, view.busy),
  )
}

export function generatedCodes(result: CreatedCodes, t: CodeCopy, done: () => void): HTMLElement {
  const text = result.codes.join('\n')
  const feedback = h('span', { role: 'status' })
  const copy = action(t.copy, () => {
    if (!navigator.clipboard) {
      feedback.textContent = t.copyFailed
      return
    }
    void navigator.clipboard
      .writeText(text)
      .then(() => {
        feedback.textContent = t.copied
      })
      .catch(() => {
        feedback.textContent = t.copyFailed
      })
  })
  const download = action(t.download, () => {
    const url = URL.createObjectURL(new Blob([text + '\n'], { type: 'text/plain;charset=utf-8' }))
    const link = h('a', { attrs: { href: url, download: 'supershare-' + result.batch.id + '.txt' } })
    link.click()
    window.setTimeout(() => URL.revokeObjectURL(url), 1000)
  })
  return h(
    'section',
    { className: 'code-panel' },
    h('h2', null, t.savedCodes),
    h('p', null, t.once),
    h('pre', { className: 'code-plaintext', attrs: { tabindex: '0' } }, text),
    h('div', { className: 'code-actions' }, copy, download, action(t.saved, done), feedback),
  )
}
