import type { CodeBatch, CodePreview } from '../../../src/model'
import { renderNotice } from '../chrome'
import { h } from '../dom'
import { icon } from '../icons'
import type { CopyCatalog } from '../locales'
import type { CodeCopy } from './copy'

export type RevokeRequest =
  | { readonly kind: 'batch'; readonly batch: CodeBatch }
  | { readonly kind: 'code'; readonly batch: CodeBatch; readonly code: CodePreview }

export interface RevokeDialogOptions {
  readonly request: RevokeRequest
  readonly copy: CodeCopy
  readonly t: CopyCatalog
  readonly onConfirm: () => Promise<string | null>
  readonly onClose: () => void
}

function batchLabel(batch: CodeBatch): string {
  return batch.note ?? batch.id.slice(0, 8)
}

function renderTargetPreview(request: RevokeRequest, copy: CodeCopy): HTMLElement {
  const { batch } = request
  if (request.kind === 'batch') {
    const meta = batch.note === null ? copy[batch.plan] : `${batch.id.slice(0, 8)} · ${copy[batch.plan]}`
    return h(
      'div',
      { className: 'dialog-preview' },
      h(
        'div',
        { className: 'dialog-preview-head' },
        h('strong', { title: batch.id }, batchLabel(batch)),
        h('span', { className: 'code-status' }, `${copy.used} ${batch.total_used_count} / ${batch.code_count * batch.max_uses}`),
      ),
      h('small', { className: 'dialog-preview-meta' }, meta),
    )
  }

  const { code } = request
  return h(
    'div',
    { className: 'dialog-preview' },
    h(
      'div',
      { className: 'dialog-preview-head' },
      h(
        'span',
        { className: 'revoke-code-id' },
        h('small', null, `#${code.seq}`),
        h('code', null, code.preview),
      ),
      h('span', { className: 'code-status' }, `${code.used_count} / ${batch.max_uses}`),
    ),
    h('small', { className: 'dialog-preview-meta', title: batch.id }, `${batchLabel(batch)} · ${copy[batch.plan]}`),
  )
}

export function openRevokeDialog(options: RevokeDialogOptions): HTMLDialogElement {
  const { request, copy, t, onConfirm, onClose } = options
  const isBatch = request.kind === 'batch'
  const titleText = isBatch ? copy.revokeBatch : copy.revokeCode
  const confirmLabel = isBatch ? copy.confirmRevokeBatch : copy.confirmRevokeCode
  const warningText = isBatch ? copy.confirmBatch : copy.confirmCode

  let submitting = false
  const errorSlot = h('div', { className: 'dialog-error-slot' })
  const cancelBtn = h('button', { className: 'secondary', attrs: { type: 'button' } }, t.cancel)
  const confirmBtn = h('button', { className: 'destructive', attrs: { type: 'button' } }, confirmLabel)

  const closeCleanly = (): void => {
    if (submitting || !dialog.isConnected) return
    dialog.close()
    dialog.remove()
    onClose()
  }

  cancelBtn.addEventListener('click', closeCleanly)
  confirmBtn.addEventListener('click', () => {
    void (async () => {
      if (submitting) return
      submitting = true
      errorSlot.replaceChildren()
      cancelBtn.disabled = true
      confirmBtn.disabled = true
      confirmBtn.replaceChildren(icon('loader', 15), copy.revoking)

      const errorMessage = await onConfirm()
      if (!dialog.isConnected) return
      if (errorMessage === null) {
        dialog.close()
        dialog.remove()
        onClose()
        return
      }

      submitting = false
      cancelBtn.disabled = false
      confirmBtn.disabled = false
      confirmBtn.replaceChildren(confirmLabel)
      const notice = renderNotice({ kind: 'error', format: () => errorMessage }, t)
      if (notice !== null) errorSlot.replaceChildren(notice)
      confirmBtn.focus()
    })()
  })

  const dialog = h(
    'dialog',
    {
      attrs: { 'aria-labelledby': 'revoke-dialog-heading' },
      on: {
        cancel: event => {
          event.preventDefault()
          closeCleanly()
        },
        click: event => {
          if (event.target === dialog) closeCleanly()
        },
      },
    },
    h('h2', { id: 'revoke-dialog-heading' }, titleText),
    renderTargetPreview(request, copy),
    h('p', { className: 'dialog-warning' }, warningText),
    errorSlot,
    h('div', { className: 'dialog-actions' }, cancelBtn, confirmBtn),
  )

  document.body.appendChild(dialog)
  dialog.showModal()
  // Default focus on Cancel prevents accidental Enter confirmation on irreversible revocation.
  cancelBtn.focus()
  return dialog
}
