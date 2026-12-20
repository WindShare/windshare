import { useLayoutEffect, useRef, useState, type FormEvent } from 'react'
import { PortalIcon } from '../portal/PortalIcon'
import {
  classifyCryptoIntentError,
  createCryptoIntent,
  DonateApiError,
  fetchCheckoutConfig,
  type CryptoIntentErrorKind,
} from './api'
import {
  CRYPTO_PRESET_AMOUNTS,
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  countCodePoints,
  validateCryptoCheckoutInput,
  type CryptoCheckoutValidationReason,
} from './format'
import { useDonateCopy } from './locales/use-donate-copy'
import { checkoutProof } from './turnstile'
import type { useCheckoutDraft } from './use-checkout-draft'

type Submission =
  | { kind: 'ready' | 'preparing' | 'verifying' | 'submitting' }
  | { kind: 'invalid'; reason: CryptoCheckoutValidationReason }
  | { kind: 'failed'; reason: CryptoIntentErrorKind }

interface Props {
  readonly draft: ReturnType<typeof useCheckoutDraft>
  readonly onSwitchToDirect: () => void
}

function resolveCryptoValidationError(
  reason: CryptoCheckoutValidationReason,
  t: ReturnType<typeof useDonateCopy>,
): string {
  switch (reason) {
    case 'amount_below_min':
      return t.cryptoErrBelowMin
    case 'amount_above_max':
      return t.cryptoErrAboveMax
    case 'invalid_amount':
      return t.cryptoErrInvalid
    case 'display_name_too_long':
      return t.cryptoErrNameTooLong
    case 'message_too_long':
      return t.cryptoErrMessageTooLong
  }
}

function checkoutError(state: Submission, t: ReturnType<typeof useDonateCopy>): string | null {
  if (state.kind === 'invalid') return resolveCryptoValidationError(state.reason, t)
  if (state.kind !== 'failed') return null
  switch (state.reason) {
    case 'unavailable': return t.cryptoErrUnavailable
    case 'rate_limited': return t.cryptoErrRateLimited
    case 'verification_failed': return t.cryptoErrVerification
    case 'invalid_amount': return t.cryptoErrInvalid
    case 'failed': return t.cryptoErrFailed
  }
}

function buttonLabel(state: Submission, seconds: number, t: ReturnType<typeof useDonateCopy>) {
  if (seconds > 0) return t.cryptoRetryAfter(seconds)
  switch (state.kind) {
    case 'preparing': return t.cryptoPreparing
    case 'verifying': return t.cryptoVerifying
    case 'submitting': return t.cryptoSubmitting
    case 'failed': return t.cryptoRetry
    default: return t.cryptoCta
  }
}

export function CryptoCheckoutForm({ draft, onSwitchToDirect }: Props) {
  const t = useDonateCopy()
  const { preset, customAmount, displayName, message } = draft.fields
  const [state, setState] = useState<Submission>({ kind: 'ready' })
  const active = useRef<AbortController | null>(null)
  const container = useRef<HTMLDivElement>(null)
  const busy = state.kind === 'preparing' || state.kind === 'verifying' || state.kind === 'submitting'
  const error = checkoutError(state, t)
  const offerDirect = state.kind === 'failed' && state.reason !== 'invalid_amount'

  // Soft validation avoids interrupting CJK IME composition near the cap.
  const displayNameCount = countCodePoints(displayName)
  const displayNameOverLimit = displayNameCount > MAX_DISPLAY_NAME_CODEPOINTS
  const messageCount = countCodePoints(message)
  const messageOverLimit = messageCount > MAX_MESSAGE_CODEPOINTS

  function change(patch: Partial<typeof draft.fields>) {
    draft.update(patch)
    if (draft.retrySeconds === 0) setState({ kind: 'ready' })
  }

  // Cancel before a newly selected channel can race a late checkout redirect.
  useLayoutEffect(() => {
    function cancel() {
      active.current?.abort()
      active.current = null
    }
    function restore(event: PageTransitionEvent) {
      if (!event.persisted) return
      cancel()
      setState({ kind: 'ready' })
    }
    window.addEventListener('pageshow', restore)
    return () => {
      window.removeEventListener('pageshow', restore)
      cancel()
    }
  }, [])

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (active.current || draft.retrySeconds > 0 || !container.current) return
    const validated = validateCryptoCheckoutInput({ rawAmount: preset ?? customAmount, displayName, message })
    if (!validated.ok) {
      setState({ kind: 'invalid', reason: validated.reason })
      return
    }

    const controller = new AbortController()
    active.current = controller
    const { signal } = controller
    setState({ kind: 'preparing' })
    try {
      const { turnstile } = await fetchCheckoutConfig(signal)
      signal.throwIfAborted()
      let token: string | undefined
      if (turnstile) {
        setState({ kind: 'verifying' })
        token = await checkoutProof(container.current, turnstile, signal).catch(() => undefined)
        if (signal.aborted) return
        if (!token) {
          active.current = null
          setState({ kind: 'failed', reason: 'verification_failed' })
          return
        }
      }
      setState({ kind: 'submitting' })
      const response = await createCryptoIntent({
        displayName: validated.displayName,
        message: validated.message,
        amountUsd: validated.amountUsd,
        ...(token ? { turnstileToken: token } : {}),
      }, signal)
      if (!signal.aborted) window.location.assign(response.invoiceUrl)
    } catch (cause) {
      if (signal.aborted) return
      active.current = null
      if (cause instanceof DonateApiError && cause.retryAfterSeconds) draft.wait(cause.retryAfterSeconds)
      setState({ kind: 'failed', reason: classifyCryptoIntentError(cause) })
    }
  }

  return (
    <form className="donate-crypto-form" onSubmit={event => void handleSubmit(event)} noValidate>
      <fieldset className="donate-crypto-fields" disabled={busy}>
        <div className="donate-field">
          <span className="donate-field-label">{t.cryptoAmountLabel}</span>
          <div className="donate-amount-grid" role="group" aria-label={t.cryptoAmountLabel}>
            {CRYPTO_PRESET_AMOUNTS.map(amount => (
              <button
                key={amount}
                type="button"
                className="donate-amount-chip"
                aria-pressed={preset === amount}
                onClick={() => change({ preset: amount })}
              >
                ${amount}
              </button>
            ))}
            <button
              type="button"
              className="donate-amount-chip"
              aria-pressed={preset === null}
              onClick={() => change({ preset: null })}
            >
              {t.cryptoCustom}
            </button>
          </div>
          {preset === null && (
            <input
              type="text"
              inputMode="decimal"
              className="donate-input"
              value={customAmount}
              placeholder={t.cryptoCustomPlaceholder}
              aria-label={t.cryptoCustom}
              onChange={event => change({ customAmount: event.target.value })}
            />
          )}
        </div>

        <label className="donate-field">
          <span className="donate-field-head">
            <span className="donate-field-label">{t.cryptoNameLabel}</span>
            {displayNameOverLimit && (
              <span className="donate-counter donate-counter-over" aria-hidden="true">
                {displayNameCount}/{MAX_DISPLAY_NAME_CODEPOINTS}
              </span>
            )}
          </span>
          <input
            type="text"
            className="donate-input"
            value={displayName}
            aria-invalid={displayNameOverLimit || undefined}
            placeholder={t.cryptoNamePlaceholder}
            onChange={event => change({ displayName: event.target.value })}
          />
        </label>

        <label className="donate-field">
          <span className="donate-field-head">
            <span className="donate-field-label">{t.cryptoMessageLabel}</span>
            <span
              className={messageOverLimit ? 'donate-counter donate-counter-over' : 'donate-counter'}
              aria-hidden="true"
            >
              {messageCount}/{MAX_MESSAGE_CODEPOINTS}
            </span>
          </span>
          <textarea
            className="donate-textarea"
            rows={3}
            value={message}
            aria-invalid={messageOverLimit || undefined}
            placeholder={t.cryptoMessagePlaceholder}
            onChange={event => change({ message: event.target.value })}
          />
        </label>
      </fieldset>

      {error && (
        <div className="donate-error-block" role="alert">
          <p className="donate-error">{error}</p>
          {offerDirect && (
            <button type="button" className="donate-inline-action" onClick={onSwitchToDirect}>
              <span>{t.cryptoSwitchToDirect}</span>
              <PortalIcon name="arrow" size={14} />
            </button>
          )}
        </div>
      )}

      <div>
        <div ref={container} className="donate-checkout-verification" />
        <button type="submit" className="portal-btn-primary" disabled={busy || draft.retrySeconds > 0}>
          <span>{buttonLabel(state, draft.retrySeconds, t)}</span>
          {!busy && draft.retrySeconds === 0 && <PortalIcon name="arrow" size={18} />}
        </button>
      </div>
      <p className="donate-note">{t.cryptoNotice}</p>
    </form>
  )
}
