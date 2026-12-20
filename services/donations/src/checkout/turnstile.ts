import type { DonationsEnv } from '../env'
import { postJsonOutbound, type FetchLike } from '../providers'

const SITEVERIFY_URL = 'https://challenges.cloudflare.com/turnstile/v0/siteverify'
const VERIFY_TIMEOUT_MS = 4_000
const MAX_TOKEN_LENGTH = 2048
export const CHECKOUT_ACTION = 'donation_crypto_checkout'

export type CheckoutVerification =
  | { kind: 'disabled' }
  | { kind: 'misconfigured' }
  | { kind: 'turnstile'; siteKey: string; secret: string }

export function checkoutVerification(env: DonationsEnv): CheckoutVerification {
  const { DONATE_TURNSTILE_SITE_KEY: siteKey, DONATE_TURNSTILE_SECRET: secret } = env
  // The public website and Worker roll out independently. A partial key rotation
  // must never silently change an enabled deployment back to unverified checkout.
  if (siteKey === undefined && secret === undefined) return { kind: 'disabled' }
  if (!siteKey?.trim() || !secret?.trim()) return { kind: 'misconfigured' }
  return { kind: 'turnstile', siteKey: siteKey.trim(), secret: secret.trim() }
}

export type VerificationFailure = 'invalid_token' | 'verification_unavailable' | 'wrong_hostname' | 'wrong_action'

export async function verifyCheckout(
  secret: string,
  token: unknown,
  origin: string,
  fetchFn: FetchLike,
): Promise<VerificationFailure | null> {
  if (typeof token !== 'string' || token.length > MAX_TOKEN_LENGTH || !token.trim()) return 'invalid_token'

  const result = await postJsonOutbound(
    SITEVERIFY_URL, { secret, response: token }, {}, fetchFn, VERIFY_TIMEOUT_MS,
  )
  if (!result.ok) return 'verification_unavailable'
  return checkProof(result.json, new URL(origin).hostname)
}

function checkProof(data: unknown, hostname: string): VerificationFailure | null {
  if (typeof data !== 'object' || data === null || !('success' in data)) return 'verification_unavailable'
  if (data.success !== true) {
    const codes = 'error-codes' in data ? data['error-codes'] : null
    return Array.isArray(codes) && codes.some(code => code === 'invalid-input-response' || code === 'timeout-or-duplicate')
      ? 'invalid_token'
      : 'verification_unavailable'
  }
  // Both official sites share one widget. Accept proof only for the submitting
  // origin and this operation, even if the widget is used elsewhere later.
  if (!('hostname' in data) || data.hostname !== hostname) return 'wrong_hostname'
  if (!('action' in data) || data.action !== CHECKOUT_ACTION) return 'wrong_action'
  return null
}
