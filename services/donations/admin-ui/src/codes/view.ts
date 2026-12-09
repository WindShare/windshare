import type { CodeBatch, CodePage, CodePreview, CreatedCodes } from '../../../src/model'
import { renderReadError } from '../chrome'
import { h } from '../dom'
import { formatCount, formatDateTime } from '../format'
import { getCopy } from '../locales'
import type { Locale } from '../preferences'
import { codeCopy, type CodeCopy } from './copy'
import {
  DeliveredCodes,
  formatDeliveredCodes,
  selectionCoversBatch,
  type DeliveredCodesCallbacks,
  type PreservedCodesStatus,
} from './delivered-codes'
import type { BatchDetails, BatchLoadState, RevokeRequest } from './controller'

export type { BatchDetails, BatchLoadState }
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

type BatchStatus = 'active' | 'exhausted' | 'expired' | 'revoked'

const BATCH_STATUS_BADGE: Readonly<Record<BatchStatus, string>> = {
  active: 'badge good',
  exhausted: 'badge',
  expired: 'badge warning',
  revoked: 'badge danger',
}

function batchStatus(b: CodeBatch): BatchStatus {
  if (b.revoked) return 'revoked'
  if (b.expires_at !== null && b.expires_at <= Date.now() / 1000) return 'expired'
  return b.total_used_count >= b.code_count * b.max_uses ? 'exhausted' : 'active'
}

function codeUsageCell(t: CodeCopy, code: CodePreview, maxUses: number, locale: Locale): HTMLElement {
  const summary = `${formatCount(code.used_count, locale)} / ${formatCount(maxUses, locale)}`
  if (code.last_redeemed_at === null) {
    return h('span', { className: 'code-usage' }, summary)
  }
  const stamp = formatDateTime(code.last_redeemed_at, locale)
  return h(
    'span',
    { className: 'code-usage' },
    summary,
    h('span', { className: 'meta-sep', attrs: { 'aria-hidden': 'true' } }, '·'),
    h(
      'time',
      {
        className: 'code-last-redeemed',
        title: `${t.lastRedeemed}: ${stamp.iso}`,
        attrs: { datetime: stamp.iso },
      },
      stamp.label,
    ),
  )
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
        codeUsageCell(t, c, batch.max_uses, view.locale),
        c.revoked
          ? h('span', { className: 'code-row-action badge danger' }, t.revoked)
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
  const currentStatus = batchStatus(batch)
  const fmt = (value: number): string => formatCount(value, view.locale)
  const totalCapacity = batch.code_count * batch.max_uses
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
      h('span', { className: BATCH_STATUS_BADGE[currentStatus] }, t[currentStatus]),
    ),
    h(
      'div',
      { className: 'code-actions' },
      h(
        'span',
        { className: 'code-batch-usage' },
        `${t.used} ${fmt(batch.total_used_count)} / ${fmt(totalCapacity)}`,
        h('span', { className: 'meta-sep', attrs: { 'aria-hidden': 'true' } }, '·'),
        h('span', { className: 'code-breakdown' }, t.batchSpec(batch.code_count, batch.max_uses, fmt)),
      ),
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

export interface GeneratedCodesView {
  readonly element: HTMLElement
  localize(next: CodeCopy): void
  setPreservedStatus(status: PreservedCodesStatus): void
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
  callbacks: DeliveredCodesCallbacks,
): GeneratedCodesView {
  let copy = initialCopy
  let feedbackState: CopyFeedbackState = 'none'
  let preservedStatus: PreservedCodesStatus = 'none'
  const text = formatDeliveredCodes(result.codes)
  const heading = h('h2', null, copy.savedCodes)
  const statusBadge = h('span', { className: 'badge warning', attrs: { hidden: true } })
  const hint = h('p', null, copy.once)
  const feedback = h('span', { className: 'code-feedback', role: 'status' })

  const syncPreservedBadge = (): void => {
    if (preservedStatus === 'none') {
      statusBadge.hidden = true
      statusBadge.textContent = ''
      return
    }
    statusBadge.hidden = false
    statusBadge.className = preservedStatus === 'unsaved' ? 'badge warning' : 'badge good'
    statusBadge.textContent =
      preservedStatus === 'unsaved' ? copy.preservedUnsaved : copy.preservedSaved
  }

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
    },
    text,
  )

  const element = h(
    'section',
    {
      className: 'code-panel',
      // Count manual Ctrl+C as saved only when the copied selection covers every code in the
      // batch, keeping single-code ergonomics without disarming guards after a partial copy.
      on: {
        copy: event => {
          if (event.defaultPrevented) return
          const selection = window.getSelection()
          if (selection === null || selection.isCollapsed) return
          if (selectionCoversBatch(selection.toString(), text)) {
            setFeedback('copied')
            callbacks.onSaved()
          }
        },
      },
    },
    h('div', { className: 'code-panel-head' }, heading, statusBadge),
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
    syncPreservedBadge()
  }

  const setPreservedStatus = (status: PreservedCodesStatus): void => {
    preservedStatus = status
    syncPreservedBadge()
  }

  return { element, localize, setPreservedStatus }
}

export function createBrowserDeliveredCodes(
  locale: Locale,
  onChange: () => void,
): DeliveredCodes<GeneratedCodesView> {
  return new DeliveredCodes({
    locale,
    onChange,
    host: {
      confirm: message => window.confirm(message),
      addBeforeUnload: listener => window.addEventListener('beforeunload', listener),
      removeBeforeUnload: listener => window.removeEventListener('beforeunload', listener),
    },
    createView: generatedCodes,
  })
}
