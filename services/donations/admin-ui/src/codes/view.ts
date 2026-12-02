import type { CodeBatch, CodePage, CodePreview, CreatedCodes } from '../../../src/model'
import { renderReadError } from '../chrome'
import { h } from '../dom'
import { formatDateTime } from '../format'
import { getCopy } from '../locales'
import type { Locale } from '../preferences'
import { codeCopy, type CodeCopy } from './copy'
import type { RevokeRequest } from './revoke-dialog'

export type BatchLoadState = 'idle' | 'loading' | 'loaded' | 'failed'

export interface BatchDetails {
  batchId: string
  page: CodePage<CodePreview>
}
export interface BatchView {
  locale: Locale
  batches: CodePage<CodeBatch>
  loadState: BatchLoadState
  loadError: string | null
  details: BatchDetails | null
  busy: boolean
  toggle(id: string): void
  moreBatches(): void
  moreCodes(): void
  retry(): void
  revoke(request: RevokeRequest): void
}

function action(label: string, click: () => void, disabled = false): HTMLButtonElement {
  return h('button', { className: 'secondary', attrs: { type: 'button', disabled }, on: { click } }, label)
}

function dangerAction(
  label: string,
  click: () => void,
  disabled = false,
  extraClass = '',
): HTMLButtonElement {
  const className = extraClass ? `quiet danger-text ${extraClass}` : 'quiet danger-text'
  return h('button', { className, attrs: { type: 'button', disabled }, on: { click } }, label)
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
        h('span', { className: 'code-usage' }, c.used_count + ' / ' + batch.max_uses),
        c.revoked
          ? h('span', { className: 'code-row-action code-status' }, t.revoked)
          : dangerAction(
              t.revokeCode,
              () => view.revoke({ kind: 'code', batch, code: c }),
              view.busy || batch.revoked,
              'code-row-action',
            ),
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
  // Keep expired and exhausted items revocable: revocation also terminates 24h idempotent
  // replays immediately, and client-side expiry checks can skew ahead of server time.
  const revoke = dangerAction(
    t.revokeBatch,
    () => view.revoke({ kind: 'batch', batch }),
    view.busy || batch.revoked,
  )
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
      revoke,
    ),
    details && detailRows(t, batch, view, details),
  )
}

function emptyListState(view: BatchView, t: CodeCopy): HTMLElement | null {
  if (view.batches.items.length > 0) return null
  if (view.loadState === 'failed' && view.loadError !== null) {
    const message = view.loadError
    return renderReadError(() => message, getCopy(view.locale), view.retry)
  }
  const loading = view.loadState === 'idle' || view.loadState === 'loading' || view.busy
  return h('p', null, loading ? t.loading : t.empty)
}

export function batchList(view: BatchView): HTMLElement {
  const t = codeCopy(view.locale)
  return h(
    'section',
    { className: 'code-panel', attrs: { 'aria-busy': String(view.busy) } },
    h('h2', null, t.batches),
    ...view.batches.items.map(batch => batchRow(batch, view)),
    emptyListState(view, t),
    view.batches.nextCursor !== null && action(t.more, view.moreBatches, view.busy),
  )
}

const BLOB_REVOKE_DELAY_MS = 1000

type CopyFeedbackState = 'none' | 'copied' | 'failed'

export interface GeneratedCodesCallbacks {
  readonly onSaved: () => void
  readonly onDone: () => void
}

export interface GeneratedCodesView {
  readonly element: HTMLElement
  localize(next: CodeCopy): void
}

function feedbackText(state: CopyFeedbackState, t: CodeCopy): string {
  if (state === 'copied') return t.copied
  if (state === 'failed') return t.copyFailed
  return ''
}

function feedbackClass(state: CopyFeedbackState): string {
  if (state === 'copied') return 'code-feedback is-copied'
  if (state === 'failed') return 'code-feedback is-error'
  return 'code-feedback'
}

export function generatedCodes(
  result: CreatedCodes,
  initialCopy: CodeCopy,
  callbacks: GeneratedCodesCallbacks,
): GeneratedCodesView {
  let copy = initialCopy
  let feedbackState: CopyFeedbackState = 'none'
  const text = result.codes.join('\n')
  const heading = h('h2', null, copy.savedCodes)
  const hint = h('p', null, copy.once)
  const feedback = h('span', { className: 'code-feedback', role: 'status' })

  const setFeedback = (state: CopyFeedbackState): void => {
    feedbackState = state
    feedback.className = feedbackClass(state)
    feedback.textContent = feedbackText(state, copy)
  }

  const copyBtn = h(
    'button',
    {
      attrs: { type: 'button' },
      on: {
        click: () => {
          if (!navigator.clipboard) {
            setFeedback('failed')
            return
          }
          void navigator.clipboard
            .writeText(text)
            .then(() => {
              setFeedback('copied')
              callbacks.onSaved()
            })
            .catch(() => {
              setFeedback('failed')
            })
        },
      },
    },
    copy.copy,
  )

  const downloadBtn = action(copy.download, () => {
    const url = URL.createObjectURL(new Blob([text + '\n'], { type: 'text/plain;charset=utf-8' }))
    const link = h('a', { attrs: { href: url, download: 'supershare-' + result.batch.id + '.txt' } })
    link.click()
    callbacks.onSaved()
    window.setTimeout(() => URL.revokeObjectURL(url), BLOB_REVOKE_DELAY_MS)
  })

  const doneBtn = h(
    'button',
    {
      className: 'quiet code-done',
      attrs: { type: 'button' },
      on: { click: callbacks.onDone },
    },
    copy.saved,
  )

  const plaintext = h(
    'pre',
    {
      className: 'code-plaintext',
      attrs: { tabindex: '0' },
      // Manual Ctrl+C from the code box counts as saving so single-code users aren't nagged.
      on: { copy: () => callbacks.onSaved() },
    },
    text,
  )

  const element = h(
    'section',
    { className: 'code-panel' },
    heading,
    hint,
    plaintext,
    h('div', { className: 'code-actions' }, copyBtn, downloadBtn, feedback, doneBtn),
  )

  const localize = (next: CodeCopy): void => {
    copy = next
    heading.textContent = copy.savedCodes
    hint.textContent = copy.once
    copyBtn.textContent = copy.copy
    downloadBtn.textContent = copy.download
    doneBtn.textContent = copy.saved
    feedback.textContent = feedbackText(feedbackState, copy)
  }

  return { element, localize }
}
