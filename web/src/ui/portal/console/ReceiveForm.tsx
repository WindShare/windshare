import { useRef } from 'react'
import type { ReceiveCommands } from '../../capability/receive-entry'
import { PortalIcon } from '../PortalIcon'
import { usePortalCopy } from '../locales/use-portal-copy'
import { formatReceiveFeedback, useReceiveForm } from '../../capability/use-receive-form'
import { shellCopy } from '../../locales/shell'
import { keyInputCopy } from '../../locales/key-input'
import { useCopy } from '../../preferences/use-preferences'

export function ReceiveForm({ controller, active }: {
  readonly controller: ReceiveCommands
  readonly active: boolean
}) {
  const t = usePortalCopy()
  const keyCopy = useCopy(keyInputCopy)
  const inputRef = useRef<HTMLInputElement>(null)
  const shell = useCopy(shellCopy)
  const form = useReceiveForm(controller, inputRef, 'portal', active)
  const actionLabel = form.isCode ? keyCopy.pickup : t.receive
  const feedbackText = formatReceiveFeedback(form.feedbackStatus, keyCopy, actionLabel)

  return (
    <form className="portal-key-form" onSubmit={form.handleSubmit}>
      <div className="portal-panel-heading">
        <h2>{t.receiveTitle}</h2>
        <p>{t.receiveDescription}</p>
      </div>
      <div className="portal-field">
        <label htmlFor="portal-share-key">{t.receiveLabel}</label>
        <div className="portal-key-input-wrapper" data-invalid={form.invalid || undefined}>
          <PortalIcon name="link" size={18} />
          <input ref={inputRef} id="portal-share-key" type="text" className="portal-key-input"
            placeholder={keyCopy.receivePlaceholder} value={form.value}
            onChange={event => form.handleChange(event.target.value)}
            aria-invalid={form.invalid || undefined}
            aria-describedby="portal-clipboard-feedback" autoComplete="off"
            autoCapitalize="off" autoCorrect="off" spellCheck={false} required />
          {form.submitting ? <button type="button" className="portal-btn-paste" onClick={form.cancel}>
            {shell.cancel}
          </button> : <button type="button" className="portal-btn-paste" onClick={() => { void form.handlePaste() }}
            disabled={form.readingClipboard} aria-label={keyCopy.pasteLabel}>
            <PortalIcon name={form.feedbackStatus === 'pasted' ? 'check' : 'clipboard'} size={16} />
            <span>{form.readingClipboard ? keyCopy.reading : keyCopy.paste}</span>
          </button>}
        </div>
        <p id="portal-clipboard-feedback" className="portal-field-feedback"
          role={form.alertFeedback ? 'alert' : 'status'}
          data-state={form.feedbackStatus}>{feedbackText}</p>
      </div>
      <button type="submit" className="portal-btn-primary" disabled={!form.canSubmit}>
        {actionLabel}<PortalIcon name="arrow" size={18} />
      </button>
      <div className="portal-privacy-note"><PortalIcon name="shield" size={15} />
        <span>{t.privacy}</span>
      </div>
    </form>
  )
}
