import { randomBytes } from 'node:crypto'
import { describe, expect, it, vi } from 'vitest'
import type { DonationsEnv } from '../src/env'
import { matchesMediaType } from '../src/http/media-type'
import { handleWorkerFetch } from '../src/router'
import { computeNowPaymentsSignature } from '../src/verify'

describe('matchesMediaType', () => {
  it('accepts valid media types, OWS, empty parameter slots, and quoted parameters', () => {
    for (const valid of [
      'application/json',
      'Application/JSON',
      'application/json; charset=utf-8',
      'Application/JSON; Charset=UTF-8',
      ' \tapplication/json; charset=utf-8\t ',
      'application/json; charset="utf-8"',
      'application/json; profile="a,b;c"',
      'application/json; note="a\\"b,c;d"; charset=UTF-8',
      'application/json; note=""',
      'application/json; ;',
      'application/json\t;; charset=utf-8 ;\tprofile=v1~beta; x-token=a|b',
    ]) {
      expect(matchesMediaType(valid, 'application/json'), valid).toBe(true)
    }

    for (const valid of [
      'application/x-www-form-urlencoded',
      'Application/X-WWW-Form-Urlencoded; charset=UTF-8',
      'application/x-www-form-urlencoded; charset="utf-8"',
    ]) {
      expect(matchesMediaType(valid, 'application/x-www-form-urlencoded'), valid).toBe(true)
    }
  })

  it('rejects folded duplicate Content-Type headers, malformed parameters, and non-OWS whitespace', () => {
    for (const invalid of [
      'application/json; charset=utf-8, text/plain',
      'Application/JSON; charset=utf-8, application/json',
      'application/json, text/plain',
      'application/json; charset="unterminated',
      'application/json; note="one,two", text/plain',
      'application/json; note="value"extra',
      'application/json; charset=',
      'application/json; charset=; foo=bar',
      'application/json; charset =utf-8',
      'application/json; charset= utf-8',
      'application/json; note="a\x7fb"',
      'application/json; =value',
      'application/json; ;, text/plain',
      'application/json; bad param=1',
      'application/json\u00a0',
      'application/json; charset=utf-8\u00a0',
      'text/plain',
      'application/cbor',
      'application/problem+json',
      '',
      'application/json; note="dangling\\',
      'application/json; note="a\rb"',
      'application/json; note="a\\\nb"',
      'application/json; note="a\x00b"',
      'application/json; charset=utf-8\r\n',
    ]) {
      expect(matchesMediaType(invalid, 'application/json'), invalid).toBe(false)
    }
    expect(matchesMediaType(null, 'application/json')).toBe(false)
  })
})

const API_ORIGIN = 'https://donate.windshare.cc'
const WEB_ORIGIN = 'https://windshare.cc'
const ADMIN_PASSWORD = randomBytes(24).toString('base64url')
const AFDIAN_SECRET = 'test-afdian-secret'
const KOFI_TOKEN = 'test-kofi-token'
const IPN_SECRET = 'test-ipn-secret'
const PAYMENT = {
  payment_id: 555002, payment_status: 'finished', order_id: 'test-order', price_amount: 10, price_currency: 'usd',
}

function createHarness() {
  const limit = vi.fn(async () => ({ success: true }))
  const storage = vi.fn((): never => { throw new Error('Unexpected Durable Object access') })
  const env: DonationsEnv = {
    get DONATION_WALL() { return storage() },
    get SUPERSHARE_CODES() { return storage() },
    CHECKOUT_BURSTS: { limit },
    DONATION_BURSTS: { limit },
    AFDIAN_USER_ID: 'test-user',
    AFDIAN_TOKEN: 'test-afdian-token',
    AFDIAN_WEBHOOK_SECRET: AFDIAN_SECRET,
    ALLOWED_ORIGINS: WEB_ORIGIN,
    DONATE_API_ORIGIN: API_ORIGIN,
    DONATE_ADMIN_PASSWORD: ADMIN_PASSWORD,
    KOFI_VERIFICATION_TOKEN: KOFI_TOKEN,
    NOWPAYMENTS_API_KEY: 'test-api-key',
    NOWPAYMENTS_IPN_SECRET: IPN_SECRET,
  }
  return { env, limit, storage }
}

describe('Worker media type admission', () => {
  // Otherwise valid bodies make a missed header check reach the downstream guards.
  it.each([
    {
      path: '/v1/donations/crypto-intents',
      headers: { Origin: WEB_ORIGIN },
      body: JSON.stringify({ amountUsd: '10.00' }),
    },
    {
      path: '/v1/supershare/redeem',
      body: JSON.stringify({ code: 'WS-AAAA-BBBB-CCCC-DDDD' }),
    },
    {
      path: '/v1/admin/login',
      headers: { Origin: API_ORIGIN },
      body: JSON.stringify({ password: ADMIN_PASSWORD }),
    },
    {
      path: `/v1/donations/webhooks/afdian/${AFDIAN_SECRET}`,
      provider: 'afdian',
      body: JSON.stringify({ ec: 200, data: { order: { out_trade_no: 'test-order' } } }),
    },
    {
      path: '/v1/donations/webhooks/kofi',
      provider: 'kofi',
      body: new URLSearchParams({
        data: JSON.stringify({
          verification_token: KOFI_TOKEN, kofi_transaction_id: 'test-order',
          type: 'Donation', amount: '10.00', currency: 'USD',
        }),
      }).toString(),
    },
    {
      path: '/v1/donations/webhooks/nowpayments',
      provider: 'nowpayments',
      headers: { 'x-nowpayments-sig': computeNowPaymentsSignature(PAYMENT, IPN_SECRET) },
      body: JSON.stringify(PAYMENT),
    },
  ])('rejects invalid Content-Type before body reads, rate limiting, or storage on $path', async ({
    path, headers, body, provider,
  }) => {
    const { env, limit, storage } = createHarness()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const media = provider === 'kofi' ? 'application/x-www-form-urlencoded' : 'application/json'
    for (const values of [[`${media}; charset=utf-8`, 'text/plain'], [`${media}; charset="unterminated`]]) {
      const fields = new Headers(headers)
      for (const value of values) fields.append('Content-Type', value)
      const request = new Request(API_ORIGIN + path, { method: 'POST', headers: fields, body })
      const response = await handleWorkerFetch(request, env)

      expect(response.status).toBe(400)
      expect(await response.json()).toEqual({ error: 'unsupported_media_type' })
      expect(request.bodyUsed).toBe(false)
      expect(limit).not.toHaveBeenCalled()
      expect(storage).not.toHaveBeenCalled()
      if (provider) {
        expect(warn.mock.calls.map(([line]) => JSON.parse(line))).toEqual([{
          event: 'donation.webhook_rejected', provider, reason: 'unsupported_media_type',
        }])
        warn.mockClear()
      }
    }
  })
})
