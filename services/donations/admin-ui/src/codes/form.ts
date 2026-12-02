import { MAX_CODES, MAX_USES, MAX_NOTE_LENGTH, type BatchInput } from '../../../src/model'
import { h } from '../dom'
import type { CodeCopy } from './copy'

// Align with backend MAX_EXPIRY and keep Chromium datetime-local locked to a 4-digit year segment.
const MAX_EXPIRY_DATETIME = '9999-12-31T23:59'

type FormFieldKey = 'plan' | 'count' | 'uses' | 'expires' | 'note'

export function generationForm(t: CodeCopy, submit: (input: BatchInput) => void) {
  const plan = h(
    'select',
    null,
    h('option', { attrs: { value: 'month' } }, t.month),
    h('option', { attrs: { value: 'long_term' } }, t.long_term),
  )
  const numberField = (max: string) =>
    h('input', { attrs: { type: 'number', min: '1', max, value: '1', required: true } })
  const count = numberField(String(MAX_CODES))
  const uses = numberField(String(MAX_USES))
  const expires = h('input', { attrs: { type: 'datetime-local', max: MAX_EXPIRY_DATETIME } })
  expires.addEventListener('input', () => expires.setCustomValidity(''))
  const note = h('input', { attrs: { type: 'text', maxlength: String(MAX_NOTE_LENGTH) } })
  const labels = new Map<FormFieldKey, HTMLElement>()
  const label = (key: FormFieldKey, input: HTMLElement) => {
    const caption = h('span', null, t[key])
    labels.set(key, caption)
    return h('label', { className: 'field' }, caption, input)
  }
  const button = h('button', { attrs: { type: 'submit' } }, t.generate)
  const form = h(
    'form',
    {
      className: 'code-form',
      on: {
        submit: event => {
          event.preventDefault()
          const deadline = expires.value ? Math.floor(new Date(expires.value).getTime() / 1000) : null
          if (deadline !== null && (!Number.isFinite(deadline) || deadline <= Date.now() / 1000)) {
            expires.setCustomValidity(t.future)
            expires.reportValidity()
            return
          }
          submit({
            plan: plan.value === 'month' ? 'month' : 'long_term',
            count: count.valueAsNumber,
            max_uses: uses.valueAsNumber,
            expires_at: deadline,
            note: note.value.trim() || null,
          })
        },
      },
    },
    label('plan', plan),
    label('count', count),
    label('uses', uses),
    label('expires', expires),
    label('note', note),
    button,
  )
  function localize(next: CodeCopy): void {
    t = next
    for (const [key, caption] of labels) caption.textContent = t[key]
    for (const option of plan.options) option.text = option.value === 'month' ? t.month : t.long_term
    button.textContent = t.generate
    if (expires.validity.customError) expires.setCustomValidity(t.future)
  }
  // Clear per-batch metadata after issuance so stale titles or deadlines never leak into later batches,
  // while keeping plan/count/uses intact for repeated issuances of the same tier.
  function resetBatchMetadata(): void {
    expires.value = ''
    expires.setCustomValidity('')
    note.value = ''
  }
  return { form, button, localize, resetBatchMetadata }
}
