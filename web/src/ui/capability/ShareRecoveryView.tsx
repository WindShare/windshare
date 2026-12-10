import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { WindShareMark } from '../brand/WindShareMark'
import { shellCopy } from '../locales/shell'
import type { PortalCommands } from '../portal/commands'
import { AppearanceToggle } from '../preferences/AppearanceToggle'
import { LanguageSelect } from '../preferences/LanguageSelect'
import { useCopy } from '../preferences/use-preferences'
import { ReceiverIcon } from '../receiver-presentation/ReceiverIcon'

type ClipboardFeedback = 'idle' | 'reading' | 'pasted' | 'empty' | 'unavailable'

export function ShareRecoveryView({
  controller,
  downloads,
}: {
  readonly controller: PortalCommands
  readonly downloads: ReactNode
}) {
  const t = useCopy(shellCopy)
  const [value, setValue] = useState('')
  const [clipboardState, setClipboardState] = useState<ClipboardFeedback>('idle')
  const inputRef = useRef<HTMLInputElement>(null)
  const pasteTokenRef = useRef(0)

  useEffect(() => () => {
    pasteTokenRef.current += 1
  }, [])

  const handlePaste = async () => {
    const token = ++pasteTokenRef.current
    setClipboardState('reading')
    try {
      const text = (await navigator.clipboard.readText()).trim()
      if (token !== pasteTokenRef.current) return
      if (text.length > 0) setValue(text)
      setClipboardState(text.length > 0 ? 'pasted' : 'empty')
    } catch {
      if (token !== pasteTokenRef.current) return
      setClipboardState('unavailable')
    }
    inputRef.current?.focus()
  }

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const trimmed = value.trim()
    if (trimmed.length === 0) return
    pasteTokenRef.current += 1
    setValue('')
    setClipboardState('idle')
    void controller.submitKey(trimmed)
  }

  const feedbackText = clipboardFeedbackText(clipboardState, t)

  return <main className="receiver-shell receiver-content-pending share-recovery-surface">
    <header className="receiver-header">
      <div className="receiver-header-inner">
        <a className="brand" href="/" aria-label={t.home}>
          <WindShareMark size={32} />
          <span>WindShare</span>
        </a>
        <div className="receiver-header-actions">
          <LanguageSelect className="receiver-language" />
          <AppearanceToggle />
          {downloads}
        </div>
      </div>
    </header>
    <div className="share-workspace">
      <section className="focused-stage" aria-labelledby="share-recovery-title">
        <div className="share-recovery-card">
          <div className="share-recovery-head">
            <div className="connecting-emblem" aria-hidden="true">
              <ReceiverIcon name="lock" />
            </div>
            <h1 id="share-recovery-title">{t.recoveryTitle}</h1>
            <p>{t.recoveryDescription}</p>
          </div>
          <form className="share-recovery-form" onSubmit={handleSubmit}>
            <label className="share-recovery-label" htmlFor="share-recovery-key">
              {t.recoveryInputLabel}
            </label>
            <div className="share-recovery-input-row">
              <ReceiverIcon name="link" />
              <input
                ref={inputRef}
                id="share-recovery-key"
                name="capability-key"
                type="text"
                value={value}
                placeholder={t.recoveryPlaceholder}
                autoComplete="off"
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
                required
                onChange={event => {
                  pasteTokenRef.current += 1
                  setValue(event.target.value)
                  setClipboardState('idle')
                }}
              />
              <button
                type="button"
                className="share-recovery-paste"
                disabled={clipboardState === 'reading'}
                onClick={() => { void handlePaste() }}
              >
                <ReceiverIcon name={clipboardState === 'pasted' ? 'check' : 'clipboard'} />
                <span>{clipboardState === 'reading' ? t.recoveryReading : t.recoveryPaste}</span>
              </button>
            </div>
            <p className="share-recovery-feedback" role="status" data-state={clipboardState}>
              {feedbackText}
            </p>
            <button
              className="primary-action share-recovery-submit"
              type="submit"
              disabled={value.trim().length === 0}
            >
              {t.recoveryOpen}
            </button>
          </form>
          <div className="share-recovery-footer">
            <a className="share-recovery-home" href="/">
              <ReceiverIcon name="arrow-left" />
              <span>{t.recoveryBackHome}</span>
            </a>
            <span className="share-recovery-privacy">
              <ReceiverIcon name="lock" />
              <span>{t.recoveryEncrypted}</span>
            </span>
          </div>
        </div>
      </section>
    </div>
  </main>
}

function clipboardFeedbackText(
  state: ClipboardFeedback,
  t: typeof shellCopy.en,
): string {
  switch (state) {
    case 'pasted': return t.recoveryPasted
    case 'empty': return t.recoveryClipboardEmpty
    case 'unavailable': return t.recoveryClipboardUnavailable
    default: return ''
  }
}
