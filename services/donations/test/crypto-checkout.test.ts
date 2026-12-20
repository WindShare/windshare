import { afterEach, describe, expect, it, vi } from 'vitest'
import type { DonationsEnv } from '../src/env'
import type { FetchLike } from '../src/providers'
import { handleWorkerFetch } from '../src/router'
import {
  createInMemoryWallStoreWithDb, createUnreachableSuperShareNamespace, createWallNamespaceFromStore,
} from './wall-harness'

const ORIGIN = 'https://windshare.cc'
const API = 'https://donate.windshare.cc'
const VERIFY = 'https://challenges.cloudflare.com/turnstile/v0/siteverify'
const INVOICE = 'https://api.nowpayments.io/v1/invoice'
const ACTION = 'donation_crypto_checkout'
const PROOF = { success: true, hostname: 'windshare.cc', action: ACTION }
const TOKEN = 'test-proof'
const NOW = 1_700_000_000

function setup(overrides?: Partial<DonationsEnv>) {
  const { db, store } = createInMemoryWallStoreWithDb()
  const onCall = vi.fn()
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(store, { onCall }),
    SUPERSHARE_CODES: createUnreachableSuperShareNamespace(),
    AFDIAN_USER_ID: 'test',
    ALLOWED_ORIGINS: ORIGIN + ',https://ws.ourworld.top',
    DONATE_API_ORIGIN: API,
    NOWPAYMENTS_API_KEY: 'mock-api',
    NOWPAYMENTS_IPN_SECRET: 'mock-ipn',
    DONATE_TURNSTILE_SITE_KEY: 'test-widget',
    DONATE_TURNSTILE_SECRET: 'test-siteverify-secret',
    ...overrides,
  }
  const fetchFn = vi.fn<FetchLike>()
  const deps = { fetchFn, nowSec: () => NOW }
  const config = () => handleWorkerFetch(new Request(API + '/v1/donations/crypto-checkout', {
    headers: { Origin: ORIGIN },
  }), env, deps)
  const submit = (turnstileToken?: unknown) => handleWorkerFetch(new Request(API + '/v1/donations/crypto-intents', {
    method: 'POST',
    headers: { Origin: ORIGIN, 'Content-Type': 'application/json' },
    body: JSON.stringify({ amountUsd: '25', message: 'A note', turnstileToken }),
  }), env, deps)
  return { fetchFn, config, submit, db, store, onCall }
}

afterEach(() => vi.restoreAllMocks())

describe('hosted crypto checkout admission', () => {
  it('publishes only the widget parameters and verifies before admission and invoicing', async () => {
    const { fetchFn, config, submit, db, store, onCall } = setup()
    const policy = await config()
    expect(policy.headers.get('access-control-allow-origin')).toBe(ORIGIN)
    expect(policy.headers.get('cache-control')).toBe('no-store')
    expect(await policy.json()).toEqual({ turnstile: { siteKey: 'test-widget', action: ACTION } })
    expect(onCall).not.toHaveBeenCalled()

    const invoiceUrl = 'https://nowpayments.io/payment/?iid=test'
    fetchFn.mockResolvedValueOnce(Response.json(PROOF))
      .mockResolvedValueOnce(Response.json({ invoice_url: invoiceUrl }))
    const result = await submit(TOKEN)
    expect(result.status).toBe(201)
    const body = await result.json() as { intentId: string; invoiceUrl: string }
    expect(body.invoiceUrl).toBe(invoiceUrl)
    expect(fetchFn.mock.calls.map(([url]) => url)).toEqual([VERIFY, INVOICE])
    expect(fetchFn.mock.invocationCallOrder[0]).toBeLessThan(onCall.mock.invocationCallOrder[0]!)
    expect(onCall.mock.invocationCallOrder[0]).toBeLessThan(fetchFn.mock.invocationCallOrder[1]!)
    const verification = fetchFn.mock.calls[0]?.[1]
    expect(verification?.redirect).toBe('manual')
    expect(JSON.parse(String(verification?.body))).toEqual({ secret: 'test-siteverify-secret', response: TOKEN })
    expect(String(fetchFn.mock.calls[1]?.[1]?.body)).not.toContain(TOKEN)
    expect(store.getCryptoIntent(body.intentId, NOW)?.message).toBe('A note')
    db.close()
  })

  it('rejects missing or oversized proofs locally, including when no policy was fetched', async () => {
    const { fetchFn, onCall, submit, db } = setup()
    for (const token of [undefined, null, 42, '  ', 'x'.repeat(2049)]) {
      expect((await submit(token)).status).toBe(403)
    }
    expect(fetchFn).not.toHaveBeenCalled()
    expect(onCall).not.toHaveBeenCalled()
    db.close()
  })

  it('keeps partial configuration closed for both configuration and checkout', async () => {
    for (const overrides of [{ DONATE_TURNSTILE_SECRET: '' }, { DONATE_TURNSTILE_SITE_KEY: ' ' }]) {
      const { config, submit, fetchFn, db, onCall } = setup(overrides)
      expect((await config()).status).toBe(503)
      expect((await submit(TOKEN)).status).toBe(503)
      expect(fetchFn).not.toHaveBeenCalled()
      expect(onCall).not.toHaveBeenCalled()
      db.close()
    }
  })

  it('keeps verification failure paths away from storage and the payment provider', async () => {
    const { fetchFn, onCall, submit, db } = setup()
    const cases = [
      [Response.json({ ...PROOF, action: 'other' }), 403],
      [Response.json({ ...PROOF, hostname: 'ws.ourworld.top' }), 403],
      [Response.json({ success: false, 'error-codes': ['timeout-or-duplicate'] }), 403],
      [Response.json({ success: false, 'error-codes': ['invalid-input-secret'] }), 503],
      [Response.json({}), 503],
      [new Response('not json'), 503],
      [new Response(null, { status: 302 }), 503],
    ] as const
    for (const [response, status] of cases) {
      fetchFn.mockResolvedValueOnce(response)
      expect((await submit(TOKEN)).status).toBe(status)
    }
    fetchFn.mockRejectedValueOnce(new Error('timeout'))
    expect((await submit(TOKEN)).status).toBe(503)
    expect(fetchFn.mock.calls.every(([url]) => url === VERIFY)).toBe(true)
    expect(onCall).not.toHaveBeenCalled()
    db.close()
  })

  it('reports shared quota pressure without writing an intent or exposing the bucket to the donor', async () => {
    const { db, submit, fetchFn } = setup()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    db.prepare('INSERT INTO rate_limits (bucket_key, tokens, updated_at) VALUES (?, 0, ?)').run('crypto:global', NOW)
    fetchFn.mockResolvedValueOnce(Response.json(PROOF))

    const response = await submit(TOKEN)
    expect(response.status).toBe(429)
    expect(await response.json()).toEqual({ error: 'rate_limited' })
    expect(fetchFn.mock.calls.map(([url]) => url)).toEqual([VERIFY])
    expect(db.prepare('SELECT COUNT(*) AS n FROM crypto_intents').get()?.n).toBe(0)
    const warning = JSON.parse(String(warn.mock.calls[0]?.[0]))
    expect(warning).toMatchObject({
      event: 'donation.crypto_checkout_rejected',
      reason: 'rate_limited', limited_by: 'global', rejected: 1,
      retry_after_seconds: Number(response.headers.get('retry-after')),
    })
    expect(JSON.stringify(warning)).not.toMatch(/test-proof|A note|test-siteverify-secret/)
    db.close()
  })

  it('shares the retry contract with edge shedding and keeps token and donor data out of logs', async () => {
    const limit = vi.fn().mockResolvedValue({ success: false })
    const log = vi.spyOn(console, 'info').mockImplementation(() => {})
    const { fetchFn, onCall, submit, db } = setup({ DONATION_BURSTS: { limit } })
    const response = await submit(TOKEN)
    expect(response.status).toBe(429)
    expect(response.headers.get('retry-after')).toBe('10')
    expect(response.headers.get('access-control-expose-headers')).toBe('Retry-After')
    expect(fetchFn).not.toHaveBeenCalled()
    expect(onCall).not.toHaveBeenCalled()
    expect(JSON.stringify(log.mock.calls)).not.toMatch(/test-proof|A note|test-siteverify-secret/)
    db.close()
  })
})
