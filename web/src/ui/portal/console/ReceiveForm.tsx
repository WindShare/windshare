import { useEffect, useRef, useState, type FormEvent } from 'react'
import type { KeySubmissionOutcome, PortalCommands } from '../commands'
import { PortalIcon } from '../PortalIcon'
import { usePortalCopy, type PortalMessageKey } from '../locales/use-portal-copy'

type FieldFeedbackStatus = 'idle' | 'reading' | 'pasted' | 'empty' | 'unavailable' | 'invalid'

const FEEDBACK_MESSAGES: Record<FieldFeedbackStatus, PortalMessageKey> = {
  idle: 'clipboardIdle', reading: 'clipboardReading', pasted: 'clipboardPasted',
  empty: 'clipboardEmpty', unavailable: 'clipboardUnavailable', invalid: 'invalidInput',
}

export function ReceiveForm({ controller }: {
  readonly controller: PortalCommands
}) {
  const t = usePortalCopy()
  const [keyInput, setKeyInput] = useState('')
  const [feedbackStatus, setFeedbackStatus] = useState<FieldFeedbackStatus>('idle')
  const input = useRef<HTMLInputElement>(null)
  const pasteRequest = useRef(0)
  const submitRequest = useRef(0)

  useEffect(() => () => {
    pasteRequest.current++
    submitRequest.current++
  }, [])

  const handlePaste = async () => {
    const request = ++pasteRequest.current
    submitRequest.current++
    setFeedbackStatus('reading')
    try {
      const text = (await navigator.clipboard.readText()).trim()
      // Typing or submitting supersedes a pending clipboard permission request.
      if (request !== pasteRequest.current) return
      if (text) setKeyInput(text)
      setFeedbackStatus(text ? 'pasted' : 'empty')
    } catch {
      if (request !== pasteRequest.current) return
      setFeedbackStatus('unavailable')
    }
    input.current?.focus()
  }

  const receive = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const key = keyInput.trim()
    if (!key) return
    pasteRequest.current++
    const request = ++submitRequest.current
    const applyOutcome = (outcome: KeySubmissionOutcome) => {
      if (request !== submitRequest.current) return
      if (outcome === 'accepted') {
        setKeyInput('')
        setFeedbackStatus('idle')
        return
      }
      if (outcome === 'invalid') {
        // Keep invalid input visible so visitors can correct typos or truncated links in place.
        setFeedbackStatus('invalid')
        input.current?.focus()
      }
    }
    const outcome = controller.submitKey(key)
    if (typeof outcome === 'string') {
      applyOutcome(outcome)
      return
    }
    void outcome.then(applyOutcome, () => undefined)
  }

  const invalid = feedbackStatus === 'invalid'

  return (
    <form className="portal-key-form" onSubmit={receive}>
      <div className="portal-panel-heading">
        <h2>{t.receiveTitle}</h2>
        <p>{t.receiveDescription}</p>
      </div>
      <div className="portal-field">
        <label htmlFor="portal-share-key">{t.inputLabel}</label>
        <div className="portal-key-input-wrapper" data-invalid={invalid || undefined}>
          <PortalIcon name="link" size={18} />
          <input ref={input} id="portal-share-key" type="text" className="portal-key-input"
            placeholder={t.inputPlaceholder} value={keyInput}
            onChange={event => {
              pasteRequest.current++
              submitRequest.current++
              setKeyInput(event.target.value)
              setFeedbackStatus('idle')
            }}
            aria-invalid={invalid || undefined}
            aria-describedby="portal-clipboard-feedback" autoComplete="off"
            autoCapitalize="off" autoCorrect="off" spellCheck={false} required />
          <button type="button" className="portal-btn-paste" onClick={() => { void handlePaste() }}
            disabled={feedbackStatus === 'reading'} aria-label={t.pasteLabel}>
            <PortalIcon name={feedbackStatus === 'pasted' ? 'check' : 'clipboard'} size={16} />
            <span>{feedbackStatus === 'reading' ? t.reading : t.paste}</span>
          </button>
        </div>
        <p id="portal-clipboard-feedback" className="portal-field-feedback"
          role={invalid ? 'alert' : 'status'}
          data-state={feedbackStatus}>{t[FEEDBACK_MESSAGES[feedbackStatus]]}</p>
      </div>
      <button type="submit" className="portal-btn-primary" disabled={!keyInput.trim()}>
        {t.receive}<PortalIcon name="arrow" size={18} />
      </button>
      <div className="portal-privacy-note"><PortalIcon name="shield" size={15} />
        <span>{t.privacy}</span>
      </div>
    </form>
  )
}
