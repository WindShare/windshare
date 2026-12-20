import { withAbortSignals } from '../../contracts/cancellation'
import type { CheckoutChallenge } from './api'

const SCRIPT_URL = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'
const FLEXIBLE_MIN_WIDTH_PX = 300
const SCRIPT_TIMEOUT_MS = 10_000
const CHALLENGE_TIMEOUT_MS = 120_000

interface Turnstile {
  render(container: HTMLElement, options: {
    sitekey: string
    action: string
    appearance: 'interaction-only'
    size: 'compact' | 'flexible'
    retry: 'never'
    'response-field': false
    callback: (token: string) => void
    'error-callback': () => boolean
    'expired-callback': () => void
    'timeout-callback': () => void
    'unsupported-callback': () => void
  }): string | undefined
  remove(id: string): void
}

function loadedWidget(): Turnstile | undefined {
  return (window as Window & { turnstile?: Turnstile }).turnstile
}

async function runUntilSettled<T>(
  signal: AbortSignal,
  start: (done: (result: T) => void, fail: () => boolean) => () => void,
): Promise<T> {
  signal.throwIfAborted()
  let dispose: (() => void) | undefined
  let abort: (() => void) | undefined
  try {
    return await new Promise<T>((resolve, reject) => {
      abort = () => reject(signal.reason)
      signal.addEventListener('abort', abort, { once: true })
      dispose = start(resolve, () => {
        reject(new Error('Turnstile unavailable'))
        return true
      })
    })
  } finally {
    if (abort) signal.removeEventListener('abort', abort)
    dispose?.()
  }
}

// Load the external script only after an explicit hosted checkout submission.
// Removing a stalled script allows the next attempt to recover without a reload.
async function loadWidget(signal: AbortSignal): Promise<Turnstile> {
  const loaded = loadedWidget()
  if (loaded) return loaded
  return runUntilSettled<Turnstile>(signal, (done, fail) => {
    const script = document.createElement('script')
    script.src = SCRIPT_URL
    script.async = true
    script.onerror = fail
    script.onload = () => {
      const widget = loadedWidget()
      if (widget) done(widget)
      else fail()
    }
    document.head.append(script)
    return () => {
      script.onload = script.onerror = null
      if (!loadedWidget()) script.remove()
    }
  })
}

function solve(
  widget: Turnstile,
  container: HTMLElement,
  challenge: CheckoutChallenge,
  signal: AbortSignal,
): Promise<string> {
  return runUntilSettled<string>(signal, (done, fail) => {
    const id = widget.render(container, {
      sitekey: challenge.siteKey,
      action: challenge.action,
      appearance: 'interaction-only',
      size: container.clientWidth < FLEXIBLE_MIN_WIDTH_PX ? 'compact' : 'flexible',
      retry: 'never',
      'response-field': false,
      callback: done,
      'error-callback': fail,
      'expired-callback': fail,
      'timeout-callback': fail,
      'unsupported-callback': fail,
    })
    if (id === undefined) throw new Error('Turnstile could not render')
    return () => widget.remove(id)
  })
}

export async function checkoutProof(
  container: HTMLElement,
  challenge: CheckoutChallenge,
  signal: AbortSignal,
): Promise<string> {
  const widget = await withAbortSignals([AbortSignal.timeout(SCRIPT_TIMEOUT_MS), signal], loadWidget)
  return withAbortSignals([AbortSignal.timeout(CHALLENGE_TIMEOUT_MS), signal],
    active => solve(widget, container, challenge, active))
}
