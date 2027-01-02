import { useRef } from 'react'
import { AppIcon } from '../controls/AppIcon'
import { keyInputCopy } from '../locales/key-input'
import { shellCopy } from '../locales/shell'
import type { ReceiveCommands } from './receive-entry'
import { useCopy } from '../preferences/use-preferences'
import { AppShell } from '../shell/AppShell'
import { FocusedStage } from '../shell/FocusedStage'
import { pickupPageUrl } from './pickup-input'
import { formatReceiveFeedback, useReceiveForm } from './use-receive-form'
import './share-recovery.css'
import './pickup.css'

export default function PickupPage({ controller }: { readonly controller: ReceiveCommands }) {
  const t = useCopy(keyInputCopy)
  const shell = useCopy(shellCopy)
  const input = useRef<HTMLInputElement>(null)
  const form = useReceiveForm(controller, input, 'pickup')
  const home = new URL('.', pickupPageUrl(window.location.href)).href
  return <AppShell homeHref={home}>
    <FocusedStage ariaLabelledBy="pickup-title" preventPullRefresh={form.submitting}>
      <div className="share-recovery-card pickup-card">
        <div className="share-recovery-head">
          <div className="focused-emblem" aria-hidden="true"><AppIcon name="download" /></div>
          <h1 id="pickup-title">{t.pickupTitle}</h1>
        </div>
        <form className="share-recovery-form" autoComplete="off" onSubmit={form.handleSubmit}>
          <div className="share-recovery-input-row" data-invalid={form.invalid || undefined}>
            <input ref={input} type="text" inputMode="numeric" autoComplete="off" autoFocus
              autoCapitalize="off" autoCorrect="off" spellCheck={false} required
              aria-labelledby="pickup-title" aria-describedby="pickup-feedback" aria-invalid={form.invalid || undefined}
              placeholder="000 000 000" value={form.value}
              onChange={event => form.handleChange(event.target.value)} />
          </div>
          <p id="pickup-feedback" className="share-recovery-feedback" role={form.alertFeedback ? 'alert' : 'status'}>
            {formatReceiveFeedback(form.feedbackStatus, t, t.pickup)}
          </p>
          <button className="primary-action share-recovery-submit" type="submit" disabled={!form.canSubmit}>
            {t.pickup}
          </button>
          {form.submitting && <button type="button" className="quiet-action" onClick={form.cancel}>{shell.cancel}</button>}
        </form>
      </div>
    </FocusedStage>
  </AppShell>
}
