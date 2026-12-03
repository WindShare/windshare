import { useEffect, useRef, useState } from 'react'
import type { ExternalBrowserHandoff } from '../../document/in-app-browser'
import { WindShareMark } from '../brand/WindShareMark'
import { shellCopy } from '../locales/shell'
import { LanguageSelect } from '../preferences/LanguageSelect'
import type { Appearance } from '../preferences/model'
import { useCopy, usePreferences } from '../preferences/use-preferences'
import { copyShareUrl } from './clipboard'
import { openInBrowserCopy } from './locales'
import './open-in-browser.css'

const COPY_FEEDBACK_MS = 2400
const APPEARANCE_ORDER: readonly Appearance[] = ['system', 'light', 'dark']
const APPEARANCE_LABELS = {
  system: 'appearanceSystem',
  light: 'appearanceLight',
  dark: 'appearanceDark',
} as const satisfies Record<Appearance, keyof typeof shellCopy.en>

type CopyStatus = 'idle' | 'copied' | 'failed'

interface CopyFeedback {
  readonly shareUrl: string
  readonly status: Exclude<CopyStatus, 'idle'>
  readonly attempt: number
}

function CompassIcon({ size = 22 }: { readonly size?: number }) {
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none"
    stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <circle cx="12" cy="12" r="9" />
    <polygon points="15.8 8.2 13.6 13.6 8.2 15.8 10.4 10.4 15.8 8.2" />
  </svg>
}

function MoreDotsIcon() {
  return <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
    <circle cx="5.5" cy="12" r="1.9" />
    <circle cx="12" cy="12" r="1.9" />
    <circle cx="18.5" cy="12" r="1.9" />
  </svg>
}

function CopyStateIcon({ copied }: { readonly copied: boolean }) {
  return <svg width="17" height="17" viewBox="0 0 24 24" fill="none"
    stroke="currentColor" strokeWidth="1.85" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    {copied
      ? <path d="m5 12 4.5 4.5L19 7" />
      : <path d="M9 4H6a2 2 0 0 0-2 2v14h16V6a2 2 0 0 0-2-2h-3M9 2h6v5H9V2Z" />}
  </svg>
}

function CornerArrowIcon() {
  return <svg className="open-browser-arrow" width="34" height="44" viewBox="0 0 34 44" fill="none"
    stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M4 40C16 37 25 23 25 4" />
    <path d="M18.5 10.5 25 3.5 31 11" />
  </svg>
}

const APPEARANCE_PATHS: Record<Appearance, string> = {
  light: 'M12 8a4 4 0 1 0 0 8 4 4 0 0 0 0-8Zm0-6v2m0 16v2M2 12h2m16 0h2M5 5l1 1m12 12 1 1M5 19l1-1M18 6l1-1',
  dark: 'M20.5 14A9 9 0 0 1 10 3.5 9 9 0 1 0 20.5 14Z',
  system: 'M4 4h16a1 1 0 0 1 1 1v11H3V5a1 1 0 0 1 1-1Zm4 16h8m-4-4v4',
}

function AppearanceIcon({ appearance }: { readonly appearance: Appearance }) {
  return <svg width="16" height="16" viewBox="0 0 24 24" fill="none"
    stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d={APPEARANCE_PATHS[appearance]} />
  </svg>
}

function FooterControls() {
  const { language, appearance, update } = usePreferences()
  const next = APPEARANCE_ORDER[(APPEARANCE_ORDER.indexOf(appearance) + 1) % APPEARANCE_ORDER.length] ?? 'system'
  const appearanceLabel = shellCopy[language][APPEARANCE_LABELS[appearance]]
  return <footer className="open-browser-footer">
    <div className="open-browser-controls">
      <label className="open-browser-lang-wrap">
        <LanguageSelect className="open-browser-lang" />
        <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor"
          strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
          <path d="m6 9 6 6 6-6" />
        </svg>
      </label>
      <button type="button" className="open-browser-theme-btn" aria-label={appearanceLabel} title={appearanceLabel}
        onClick={() => update({ appearance: next })}>
        <AppearanceIcon appearance={appearance} />
      </button>
    </div>
  </footer>
}

export function OpenInBrowserView({ handoff }: { readonly handoff: ExternalBrowserHandoff }) {
  const t = useCopy(openInBrowserCopy)
  const shell = useCopy(shellCopy)
  const [feedback, setFeedback] = useState<CopyFeedback | null>(null)
  const copyAttemptRef = useRef(0)
  const fallbackInputRef = useRef<HTMLInputElement>(null)
  const { browser, shareUrl, canUseMenuHandoff } = handoff

  const activeFeedback = feedback?.shareUrl === shareUrl ? feedback : null
  const copyStatus: CopyStatus = activeFeedback?.status ?? 'idle'

  useEffect(() => () => {
    // Invalidate in-flight copy completions and drop stale feedback when the target URL changes or unmounts.
    copyAttemptRef.current += 1
    setFeedback(null)
  }, [shareUrl])

  useEffect(() => {
    if (activeFeedback?.status !== 'copied') return
    const timer = window.setTimeout(() => {
      setFeedback(current => current === activeFeedback ? null : current)
    }, COPY_FEEDBACK_MS)
    return () => window.clearTimeout(timer)
  }, [activeFeedback])

  useEffect(() => {
    if (activeFeedback?.status === 'failed') fallbackInputRef.current?.select()
  }, [activeFeedback])

  const handleCopy = async () => {
    const attempt = ++copyAttemptRef.current
    const targetUrl = shareUrl
    const ok = await copyShareUrl(targetUrl)
    if (attempt !== copyAttemptRef.current) return
    setFeedback({ shareUrl: targetUrl, status: ok ? 'copied' : 'failed', attempt })
  }

  const stepOnePrefix = t.stepOnePrefix(browser.platform)
  const stepOneSuffix = t.stepOneSuffix(browser.platform)
  const copyLabels: Record<CopyStatus, string> = {
    idle: t.copyLink,
    copied: t.copied,
    failed: t.copyRetry,
  }
  const copyLabel = copyLabels[copyStatus]

  return <div className="open-browser-page" data-platform={browser.platform}>
    <header className="open-browser-header">
      <a className="open-browser-brand" href="/" aria-label={shell.home}>
        <WindShareMark size={30} />
        <span>WindShare</span>
      </a>
      {canUseMenuHandoff && <div className="open-browser-cue" aria-hidden="true">
        <span className="open-browser-cue-label">{t.pointerLabel(browser.platform)}</span>
        <CornerArrowIcon />
      </div>}
    </header>

    <main className="open-browser-main">
      <section className="open-browser-card" aria-labelledby="open-browser-heading">
        <div className="open-browser-card-head">
          <div className="open-browser-emblem" aria-hidden="true">
            <CompassIcon size={24} />
          </div>
          <h1 id="open-browser-heading">{t.title}</h1>
          <p className="open-browser-reason">{t.reason(browser.app)}</p>
        </div>

        <ol className="open-browser-steps" aria-label={t.stepsLabel}>
          {canUseMenuHandoff ? <>
            <li className="open-browser-step">
              <span className="open-browser-step-num" aria-hidden="true">1</span>
              <span className="open-browser-step-body">
                <span>{stepOnePrefix}</span>
                <span className="open-browser-dots-chip" aria-label={t.menuButtonLabel}>
                  <MoreDotsIcon />
                </span>
                {stepOneSuffix.length > 0 && <span>{stepOneSuffix}</span>}
              </span>
            </li>
            <li className="open-browser-step">
              <span className="open-browser-step-num" aria-hidden="true">2</span>
              <span className="open-browser-step-body">
                <span>{t.stepTwoPrefix}</span>
                <span className="open-browser-target-chip">
                  <CompassIcon size={15} />
                  <span>{t.openInBrowserMenu(browser)}</span>
                </span>
              </span>
            </li>
          </> : <>
            <li className="open-browser-step">
              <span className="open-browser-step-num" aria-hidden="true">1</span>
              <span className="open-browser-step-body">{t.manualStepOne}</span>
            </li>
            <li className="open-browser-step">
              <span className="open-browser-step-num" aria-hidden="true">2</span>
              <span className="open-browser-step-body">{t.manualStepTwo}</span>
            </li>
          </>}
        </ol>

        <div className="open-browser-actions">
          <button
            type="button"
            className="open-browser-copy-btn"
            data-variant={canUseMenuHandoff ? 'secondary' : 'primary'}
            data-state={copyStatus}
            onClick={() => { void handleCopy() }}
          >
            <CopyStateIcon copied={copyStatus === 'copied'} />
            <span>{copyLabel}</span>
          </button>

          {copyStatus === 'failed' && <div className="open-browser-fallback">
            <p className="open-browser-fallback-hint" role="status">{t.copyFallback}</p>
            <input
              ref={fallbackInputRef}
              className="open-browser-fallback-input"
              type="text"
              readOnly
              value={shareUrl}
              aria-label={t.linkInputLabel}
              onFocus={event => event.currentTarget.select()}
              onClick={event => event.currentTarget.select()}
            />
          </div>}
        </div>
      </section>
    </main>

    <FooterControls />
  </div>
}
