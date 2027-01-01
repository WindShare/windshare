import { randomBytes } from 'node:crypto'
import { describe, expect, it } from 'vitest'
import type { DonationWallRpc, DonationsEnv } from '../src/env'
import { hasMediaType } from '../src/http'
import { handleWorkerFetch } from '../src/router'
import { createUnreachableSuperShareNamespace } from './wall-harness'

function requestWithContentType(contentType?: string | readonly string[]): Request {
  const headers = new Headers()
  if (typeof contentType === 'string') {
    headers.set('Content-Type', contentType)
  } else if (contentType !== undefined) {
    for (const value of contentType) {
      headers.append('Content-Type', value)
    }
  }
  return new Request('https://donate.windshare.cc/v1/test', {
    method: 'POST',
    headers,
  })
}

function requestWithRawContentType(value: string): Request {
  return {
    headers: {
      get: (name: string) => (name.toLowerCase() === 'content-type' ? value : null),
    },
  } as unknown as Request
}

function createUnreachableWallNamespace(): DurableObjectNamespace<DonationWallRpc> {
  return {
    idFromName() {
      throw new Error('unexpected DONATION_WALL Durable Object RPC')
    },
    get() {
      throw new Error('unexpected DONATION_WALL Durable Object RPC')
    },
  } as unknown as DurableObjectNamespace<DonationWallRpc>
}

function createUnreachableEnv(): DonationsEnv {
  return {
    DONATION_WALL: createUnreachableWallNamespace(),
    SUPERSHARE_CODES: createUnreachableSuperShareNamespace(),
    AFDIAN_USER_ID: 'test-user',
    ALLOWED_ORIGINS: 'https://windshare.cc',
    DONATE_API_ORIGIN: 'https://donate.windshare.cc',
    DONATE_ADMIN_PASSWORD: randomBytes(24).toString('base64url'),
    KOFI_VERIFICATION_TOKEN: 'kofi-secret-token',
    NOWPAYMENTS_API_KEY: 'np-api-key',
    NOWPAYMENTS_IPN_SECRET: 'np-ipn-secret',
  }
}

describe('hasMediaType RFC 9110 validation', () => {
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
      expect(hasMediaType(requestWithContentType(valid), 'application/json'), valid).toBe(true)
    }

    for (const valid of [
      'application/x-www-form-urlencoded',
      'Application/X-WWW-Form-Urlencoded; charset=UTF-8',
      'application/x-www-form-urlencoded; charset="utf-8"',
    ]) {
      expect(
        hasMediaType(requestWithContentType(valid), 'application/x-www-form-urlencoded'),
        valid,
      ).toBe(true)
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
    ]) {
      expect(hasMediaType(requestWithContentType(invalid), 'application/json'), invalid).toBe(false)
    }

    for (const rawInvalid of [
      'application/json; note="a\rb"',
      'application/json; note="a\\\nb"',
      'application/json; note="a\x00b"',
      'application/json; charset=utf-8\r\n',
    ]) {
      expect(hasMediaType(requestWithRawContentType(rawInvalid), 'application/json'), rawInvalid).toBe(false)
    }

    // Fetch Headers.append folds repeated Content-Type headers with ", ".
    expect(
      hasMediaType(
        requestWithContentType(['application/json; charset=utf-8', 'text/plain']),
        'application/json',
      ),
    ).toBe(false)
    expect(
      hasMediaType(
        requestWithContentType(['application/x-www-form-urlencoded; charset=utf-8', 'text/plain']),
        'application/x-www-form-urlencoded',
      ),
    ).toBe(false)
    expect(hasMediaType(requestWithContentType(), 'application/json')).toBe(false)
  })

  it('rejects folded and malformed Content-Type headers at worker routes before waking Durable Objects', async () => {
    const env = createUnreachableEnv()

    const checkoutHeaders = new Headers({ Origin: 'https://windshare.cc' })
    checkoutHeaders.append('Content-Type', 'application/json; charset=utf-8')
    checkoutHeaders.append('Content-Type', 'text/plain')
    const checkoutResponse = await handleWorkerFetch(
      new Request('https://donate.windshare.cc/v1/donations/crypto-intents', {
        method: 'POST',
        headers: checkoutHeaders,
        body: JSON.stringify({ amountUsd: '10.00' }),
      }),
      env,
    )
    expect(checkoutResponse.status).toBe(400)
    expect(await checkoutResponse.json()).toEqual({ error: 'unsupported_media_type' })

    const redeemHeaders = new Headers()
    redeemHeaders.append('Content-Type', 'application/json; charset=utf-8')
    redeemHeaders.append('Content-Type', 'text/plain')
    const redeemResponse = await handleWorkerFetch(
      new Request('https://donate.windshare.cc/v1/supershare/redeem', {
        method: 'POST',
        headers: redeemHeaders,
        body: JSON.stringify({ code: 'WS-AAAA-BBBB-CCCC' }),
      }),
      env,
    )
    expect(redeemResponse.status).toBe(400)
    expect(await redeemResponse.json()).toEqual({ error: 'unsupported_media_type' })

    const adminHeaders = new Headers({ Origin: 'https://donate.windshare.cc' })
    adminHeaders.set('Content-Type', 'application/json; charset="unterminated')
    const adminResponse = await handleWorkerFetch(
      new Request('https://donate.windshare.cc/v1/admin/login', {
        method: 'POST',
        headers: adminHeaders,
        body: JSON.stringify({ password: 'test' }),
      }),
      env,
    )
    expect(adminResponse.status).toBe(400)
    expect(await adminResponse.json()).toEqual({ error: 'unsupported_media_type' })

    const kofiHeaders = new Headers()
    kofiHeaders.append('Content-Type', 'application/x-www-form-urlencoded; charset=utf-8')
    kofiHeaders.append('Content-Type', 'text/plain')
    const kofiResponse = await handleWorkerFetch(
      new Request('https://donate.windshare.cc/v1/donations/webhooks/kofi', {
        method: 'POST',
        headers: kofiHeaders,
        body: 'data=%7B%7D',
      }),
      env,
    )
    expect(kofiResponse.status).toBe(400)
    expect(await kofiResponse.json()).toEqual({ error: 'unsupported_media_type' })
  })
})
