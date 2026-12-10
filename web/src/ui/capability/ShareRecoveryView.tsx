import { useRef, type ReactNode } from 'react'
import { keyInputCopy } from '../locales/key-input'
import { shellCopy } from '../locales/shell'
import type { PortalCommands } from '../portal/commands'
import { useCopy } from '../preferences/use-preferences'
import { ReceiverIcon } from '../receiver-presentation/ReceiverIcon'
import { AppShell } from '../shell/AppShell'
import { FocusedStage } from '../shell/FocusedStage'
import { formatKeyFormFeedback, useKeySubmissionForm } from './use-key-submission-form'
import './share-recovery.css'

export function ShareRecoveryView({
  controller,
  downloads,
}: {
  readonly controller: PortalCommands
  readonly downloads: ReactNode
}) {
  const t = useCopy(shellCopy)
  const keyCopy = useCopy(keyInputCopy)
  const inputRef = useRef<HTMLInputElement>(null)
  const form = useKeySubmissionForm(controller, inputRef)
  const feedbackText = formatKeyFormFeedback(form.feedbackStatus, keyCopy, {
    actionLabel: t.recoveryOpen,
  })

  return <AppShell className="share-recovery-surface" trailingActions={downloads}>
    <FocusedStage ariaLabelledBy="share-recovery-title">
      <div className="share-recovery-card">
        <div className="share-recovery-head">
          <div className="focused-emblem" aria-hidden="true">
            <ReceiverIcon name="lock" />
          </div>
          <h1 id="share-recovery-title">{t.recoveryTitle}</h1>
          <p>{t.recoveryDescription}</p>
        </div>
        <form className="share-recovery-form" onSubmit={form.handleSubmit}>
          <label className="share-recovery-label" htmlFor="share-recovery-key">
            {keyCopy.inputLabel}
          </label>
          <div className="share-recovery-input-row" data-invalid={form.invalid || undefined}>
            <ReceiverIcon name="link" />
            <input
              ref={inputRef}
              id="share-recovery-key"
              name="capability-key"
              type="text"
              value={form.value}
              placeholder={keyCopy.inputPlaceholder}
              aria-invalid={form.invalid || undefined}
              aria-describedby="share-recovery-feedback"
              autoComplete="off"
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              required
              onChange={event => form.handleChange(event.target.value)}
            />
            <button
              type="button"
              className="share-recovery-paste"
              disabled={form.readingClipboard}
              aria-label={keyCopy.pasteLabel}
              onClick={() => { void form.handlePaste() }}
            >
              <ReceiverIcon name={form.feedbackStatus === 'pasted' ? 'check' : 'clipboard'} />
              <span>{form.readingClipboard ? keyCopy.reading : keyCopy.paste}</span>
            </button>
          </div>
          <p
            id="share-recovery-feedback"
            className="share-recovery-feedback"
            role={form.alertFeedback ? 'alert' : 'status'}
            data-state={form.feedbackStatus}
          >
            {feedbackText}
          </p>
          <button
            className="primary-action share-recovery-submit"
            type="submit"
            disabled={!form.canSubmit}
          >
            {t.recoveryOpen}
          </button>
        </form>
        <div className="share-recovery-footer">
          <a className="share-recovery-home" href="/">
            <ReceiverIcon name="arrow-left" />
            <span>{t.recoveryBackHome}</span>
          </a>
          <span className="privacy-badge">
            <ReceiverIcon name="lock" />
            <span>{t.recoveryEncrypted}</span>
          </span>
        </div>
      </div>
    </FocusedStage>
  </AppShell>
}
