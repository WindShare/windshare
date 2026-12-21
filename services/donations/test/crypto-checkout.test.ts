import { join } from 'node:path'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { unstable_readConfig } from 'wrangler'
import { BURST_SECONDS } from '../src/edge-admission'
import type { DonationsEnv, FetchLike } from '../src/env'
import { handleWorkerFetch } from '../src/router'
import { computeNowPaymentsSignature } from '../src/verify'
import {
  createInMemoryWallStoreWithDb,
  createUnreachableSuperShareNamespace,
  createWallNamespaceFromStore,
} from './wall-harness'

const ORIGIN = 'https://windshare.cc'
const API = 'https://donate.windshare.cc'
const INVOICE = 'https://api.nowpayments.io/v1/invoice'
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
    NOWPAYMENTS_API_KEY: 'mock-api-secret',
    NOWPAYMENTS_IPN_SECRET: 'mock-ipn-secret',
    ...overrides,
  }
  const fetchFn = vi.fn<FetchLike>()
  const deps = { fetchFn, nowSec: () => NOW }
  const submit = (sourceIp = '203.0.113.10', message = 'A private note') => handleWorkerFetch(
    new Request(API + '/v1/donations/crypto-intents', {
      method: 'POST',
      headers: {
        Origin: ORIGIN,
        'Content-Type': 'application/json',
        'CF-Connecting-IP': sourceIp,
      },
      body: JSON.stringify({ amountUsd: '25', displayName: 'Donor Name', message }),
    }),
    env,
    deps,
  )
  return { fetchFn, submit, db, store, onCall, env, deps }
}

afterEach(() => vi.restoreAllMocks())

describe('hosted crypto checkout admission and observability', () => {
  it('creates an intent and invoice in a single POST without logging donor text or secrets', async () => {
    const info = vi.spyOn(console, 'log').mockImplementation(() => {})
    const { fetchFn, submit, db, store, onCall } = setup()
    const invoiceUrl = 'https://nowpayments.io/payment/?iid=test'
    fetchFn.mockResolvedValueOnce(Response.json({ invoice_url: invoiceUrl }))

    const response = await submit()
    expect(response.status).toBe(201)
    const body = await response.json() as { intentId: string; invoiceUrl: string }
    expect(body.invoiceUrl).toBe(invoiceUrl)
    expect(onCall).toHaveBeenCalledTimes(1)
    expect(fetchFn.mock.calls.map(([url]) => url)).toEqual([INVOICE])
    expect(store.getCryptoIntent(body.intentId, NOW)?.message).toBe('A private note')

    const events = info.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>)
    expect(events).toEqual([
      { event: 'donation.crypto_intent_created', intent_id: body.intentId, requested_usd_minor: 2500, has_message: true },
      { event: 'donation.crypto_invoice_created', intent_id: body.intentId },
    ])
    expect(JSON.stringify(events)).not.toMatch(/Donor Name|A private note|mock-api-secret|mock-ipn-secret/)
    db.close()
  })

  it.each([
    { type: 'phone', raw: '13812345678\u200B9', stored: '138123456789' },
    { type: 'email', raw: 'Email me directly at alice @example. live for help.' },
    { type: 'email with an unlisted suffix', raw: 'You can email alice @example. unusual!' },
    { type: 'email after thanks', raw: 'Thanks for your help please email alex @studio. design for details.' },
    { type: 'email after a comma', raw: 'Thanks for your help — email me, use alex @studio. design for details.' },
  ])('retains $type evidence through invoice settlement without storing discarded controls', async ({ raw, stored = raw }) => {
    const { fetchFn, submit, env, deps, db, store } = setup()
    const before = store.getPublicWallSnapshot()
    fetchFn.mockResolvedValueOnce(Response.json({ invoice_url: 'https://nowpayments.io/payment/?iid=test' }))
    const checkout = await submit('203.0.113.10', raw)
    expect(checkout.status).toBe(201)
    const { intentId } = await checkout.json() as { intentId: string }
    expect(db.prepare('SELECT message FROM crypto_intents WHERE intent_id = ?').get(intentId)?.message)
      .toBe(stored)
    expect(store.getCryptoIntent(intentId, NOW)?.reviewReason).toBe('pii_detected')

    const payment = { payment_id: 555004, payment_status: 'finished', order_id: intentId, price_amount: 25, price_currency: 'usd' }
    const settlement = await handleWorkerFetch(new Request(API + '/v1/donations/webhooks/nowpayments', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'x-nowpayments-sig': computeNowPaymentsSignature(payment, 'mock-ipn-secret'),
      },
      body: JSON.stringify(payment),
    }), env, deps)
    expect(settlement.status).toBe(200)
    expect(store.listAdminDonations(null).items).toMatchObject([{
      displayName: 'Donor Name', message: stored, visibility: { kind: 'pending_review', reason: 'pii_detected' },
    }])
    expect(store.getPublicWallSnapshot()).toEqual(before)
    db.close()
  })

  it('uses a dedicated tighter CHECKOUT_BURSTS binding and sheds bursts before DO admission', async () => {
    const config = join(import.meta.dirname, '..', 'wrangler.toml')
    const limits: { name: string; simple: { limit: number; period: number } }[] = unstable_readConfig({ config }).ratelimits
    const adminBursts = limits.find(binding => binding.name === 'DONATION_BURSTS')
    const checkoutBursts = limits.find(binding => binding.name === 'CHECKOUT_BURSTS')
    expect(checkoutBursts).toBeDefined()
    expect(adminBursts).toBeDefined()
    expect(checkoutBursts!.simple.period).toBe(BURST_SECONDS)
    expect(checkoutBursts!.simple.limit).toBeLessThan(adminBursts!.simple.limit)

    const adminLimit = vi.fn().mockResolvedValue({ success: true })
    const checkoutLimit = vi.fn().mockResolvedValue({ success: false })
    const info = vi.spyOn(console, 'info').mockImplementation(() => {})
    const { fetchFn, onCall, submit, db } = setup({
      DONATION_BURSTS: { limit: adminLimit },
      CHECKOUT_BURSTS: { limit: checkoutLimit },
    })

    const response = await submit()
    expect(response.status).toBe(429)
    expect(await response.json()).toEqual({ error: 'rate_limited' })
    expect(response.headers.get('retry-after')).toBe(String(BURST_SECONDS))
    expect(response.headers.get('access-control-expose-headers')).toBe('Retry-After')
    expect(checkoutLimit).toHaveBeenCalledWith({ key: 'crypto_checkout/203.0.113.10' })
    expect(adminLimit).not.toHaveBeenCalled()
    expect(fetchFn).not.toHaveBeenCalled()
    expect(onCall).not.toHaveBeenCalled()
    expect(JSON.stringify(info.mock.calls)).not.toMatch(/Donor Name|A private note|mock-api-secret/)
    db.close()
  })

  it('distinguishes global, source, and combined quota pressure without leaking bucket state to the donor', async () => {
    const { db, submit, fetchFn } = setup()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const info = vi.spyOn(console, 'log').mockImplementation(() => {})

    // Global bucket exhausted while source bucket still has tokens -> warn with limited_by: 'global'.
    db.prepare('INSERT INTO rate_limits (bucket_key, tokens, updated_at) VALUES (?, 0, ?)').run('crypto:global', NOW)
    const globalRes = await submit('203.0.113.20')
    expect(globalRes.status).toBe(429)
    expect(await globalRes.json()).toEqual({ error: 'rate_limited' })
    expect(globalRes.headers.get('access-control-expose-headers')).toBe('Retry-After')
    expect(fetchFn).not.toHaveBeenCalled()
    expect(db.prepare('SELECT COUNT(*) AS n FROM crypto_intents').get()?.n).toBe(0)
    expect(JSON.parse(String(warn.mock.calls[0]?.[0]))).toEqual({
      event: 'donation.crypto_checkout_rejected',
      reason: 'rate_limited',
      limited_by: 'global',
      retry_after_seconds: Number(globalRes.headers.get('retry-after')),
    })
    expect(JSON.stringify(warn.mock.calls)).not.toMatch(/Donor Name|A private note|mock-api-secret/)

    // Refill global bucket, exhaust one source bucket (5/min) -> info with limited_by: 'source'.
    db.prepare('DELETE FROM rate_limits WHERE bucket_key = ?').run('crypto:global')
    fetchFn.mockImplementation(async () => Response.json({ invoice_url: 'https://nowpayments.io/payment/?iid=ok' }))
    for (let i = 0; i < 5; i += 1) {
      expect((await submit('203.0.113.21')).status).toBe(201)
    }
    warn.mockClear()
    info.mockClear()
    const sourceRes = await submit('203.0.113.21')
    expect(sourceRes.status).toBe(429)
    expect(warn).not.toHaveBeenCalled()
    expect(JSON.parse(String(info.mock.calls[0]?.[0]))).toEqual({
      event: 'donation.crypto_checkout_rejected',
      reason: 'rate_limited',
      limited_by: 'source',
      retry_after_seconds: Number(sourceRes.headers.get('retry-after')),
    })

    // Exhaust global bucket again for the already-exhausted source -> warn with limited_by: 'both'.
    db.prepare('UPDATE rate_limits SET tokens = 0, updated_at = ? WHERE bucket_key = ?').run(NOW, 'crypto:global')
    const bothRes = await submit('203.0.113.21')
    expect(bothRes.status).toBe(429)
    expect(JSON.parse(String(warn.mock.calls[0]?.[0]))).toEqual({
      event: 'donation.crypto_checkout_rejected',
      reason: 'rate_limited',
      limited_by: 'both',
      retry_after_seconds: Number(bothRes.headers.get('retry-after')),
    })
    db.close()
  })

  it('logs paused checkout at info level and avoids false warnings when checkout is intentionally unconfigured', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const info = vi.spyOn(console, 'log').mockImplementation(() => {})

    const paused = setup()
    paused.store.patchConfig({ cryptoCheckoutPaused: true })
    const pausedRes = await paused.submit()
    expect(pausedRes.status).toBe(503)
    expect(await pausedRes.json()).toEqual({ error: 'crypto_checkout_paused' })
    expect(paused.fetchFn).not.toHaveBeenCalled()
    expect(warn).not.toHaveBeenCalled()
    expect(JSON.parse(String(info.mock.calls[0]?.[0]))).toEqual({
      event: 'donation.crypto_checkout_rejected',
      reason: 'crypto_checkout_paused',
    })
    paused.db.close()

    info.mockClear()
    const unconfigured = setup({ NOWPAYMENTS_API_KEY: '' })
    const unconfiguredRes = await unconfigured.submit()
    expect(unconfiguredRes.status).toBe(503)
    expect(await unconfiguredRes.json()).toEqual({ error: 'crypto_not_configured' })
    expect(unconfigured.onCall).not.toHaveBeenCalled()
    expect(warn).not.toHaveBeenCalled()
    unconfigured.db.close()
  })

  it('fails closed with CORS headers and structured error telemetry when DO RPC rejects', async () => {
    const errorLog = vi.spyOn(console, 'error').mockImplementation(() => {})
    const rpcError = Object.assign(new Error('SQLite busy'), { retryable: true, overloaded: true })
    const failingWall = {
      idFromName: () => ({ toString: () => 'wall' }),
      get: () => ({
        createCryptoIntent: async () => {
          throw rpcError
        },
      }),
    } as unknown as DonationsEnv['DONATION_WALL']

    const { submit, fetchFn, db } = setup({ DONATION_WALL: failingWall })
    const response = await submit()
    expect(response.status).toBe(503)
    expect(response.headers.get('access-control-allow-origin')).toBe(ORIGIN)
    expect(response.headers.get('cache-control')).toBe('no-store')
    expect(await response.json()).toEqual({ error: 'service_unavailable' })
    expect(fetchFn).not.toHaveBeenCalled()
    expect(JSON.parse(String(errorLog.mock.calls[0]?.[0]))).toEqual({
      event: 'donation.crypto_storage_error',
      message: 'SQLite busy',
      retryable: true,
      overloaded: true,
    })
    expect(JSON.stringify(errorLog.mock.calls)).not.toMatch(/Donor Name|A private note|mock-api-secret|mock-ipn-secret/)
    db.close()
  })
})
