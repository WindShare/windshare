import { execFileSync } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { mkdtempSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import {
  Log,
  LogLevel,
  Miniflare,
  Response as MiniflareResponse,
  convertV4MiniflareOptions,
} from 'miniflare'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type AdminDonationsPage,
  type CodeBatch,
  type CodePage,
  type CodePreview,
  type CreatedCodes,
  type DonationRecord,
  type PublicWallResponse,
} from '../src/model'
import { computeNowPaymentsSignature } from '../src/verify'

const SERVICE_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const DONATE_ORIGIN = 'https://donate.windshare.cc'
const ALLOWED_ORIGIN = 'https://windshare.cc'
const TRUSTED_PROXY_IP = '2001:db8:1::1'
// Mirror wrangler.toml so integration tests exercise the same Workers runtime flags as production.
const WORKER_COMPATIBILITY_DATE = '2026-09-28'
const WORKER_COMPATIBILITY_FLAGS = ['nodejs_compat', 'global_fetch_strictly_public'] as const

const SECRETS = Object.freeze({
  AFDIAN_USER_ID: '735de47ce57c11f1b2c95254001e7c00',
  AFDIAN_TOKEN: 'test-afdian-token',
  AFDIAN_WEBHOOK_SECRET: 'test-afdian-webhook-secret-entropy',
  KOFI_VERIFICATION_TOKEN: 'test-kofi-verification-token',
  DONATE_TURNSTILE_SITE_KEY: 'test-site-key',
  DONATE_TURNSTILE_SECRET: 'test-siteverify-secret',
  NOWPAYMENTS_API_KEY: 'test-nowpayments-api-key',
  NOWPAYMENTS_IPN_SECRET: 'test-nowpayments-ipn-secret',
  DONATE_ADMIN_PASSWORD: randomBytes(16).toString('hex'),
})

interface OutboundControl {
  afdianOrderStatus: 'ok' | 'transient_error' | 'unpaid'
  afdianSponsorMode: 'ok' | 'fail'
  afdianOrderCalls: number
  afdianSponsorCalls: number
  afdianSyncOrders: Array<{
    out_trade_no: string
    user_id: string
    total_amount: string
    status: number
    remark: string
    create_time?: number
  }>
  nowPaymentsInvoiceCalls: number
}

function createOutboundControl(): OutboundControl {
  return {
    afdianOrderStatus: 'ok',
    afdianSponsorMode: 'ok',
    afdianOrderCalls: 0,
    afdianSponsorCalls: 0,
    afdianSyncOrders: [],
    nowPaymentsInvoiceCalls: 0,
  }
}

let bundleDir = ''
let outbound: OutboundControl = createOutboundControl()
let mf: Miniflare

function buildWorkerBundle(): string {
  const outDir = mkdtempSync(path.join(tmpdir(), 'windshare-donations-mf-'))
  const wranglerBin = path.join(SERVICE_ROOT, 'node_modules', 'wrangler', 'bin', 'wrangler.js')
  execFileSync(
    process.execPath,
    [wranglerBin, 'deploy', '--dry-run', '--outdir', outDir],
    { cwd: SERVICE_ROOT, stdio: 'pipe' },
  )
  return outDir
}

function handleOutboundMock(
  control: OutboundControl,
  request: { url: string; headers: { get(name: string): string | null }; text(): Promise<string> },
): Promise<MiniflareResponse> {
  return (async () => {
    if (request.url === 'https://challenges.cloudflare.com/turnstile/v0/siteverify') {
      const proof = JSON.parse(await request.text()) as { secret: string; response: string }
      return new MiniflareResponse(JSON.stringify({
        success: proof.secret === SECRETS.DONATE_TURNSTILE_SECRET && proof.response === 'checkout-proof',
        hostname: new URL(ALLOWED_ORIGIN).hostname,
        action: 'donation_crypto_checkout',
      }), { headers: { 'Content-Type': 'application/json' } })
    }
    if (request.url === 'https://api.nowpayments.io/v1/invoice') {
      control.nowPaymentsInvoiceCalls += 1
      if (request.headers.get('x-api-key') !== SECRETS.NOWPAYMENTS_API_KEY) {
        return new MiniflareResponse(JSON.stringify({ message: 'unauthorized' }), { status: 401 })
      }
      const payload = JSON.parse(await request.text()) as { order_id: string }
      return new MiniflareResponse(
        JSON.stringify({
          id: 'inv-100',
          invoice_url: `https://nowpayments.io/payment/?iid=${payload.order_id}`,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    }

    if (request.url === 'https://afdian.com/api/open/query-order') {
      control.afdianOrderCalls += 1
      if (control.afdianOrderStatus === 'transient_error') {
        return new MiniflareResponse('upstream overloaded', { status: 503 })
      }
      const body = JSON.parse(await request.text()) as { params: string }
      const params = JSON.parse(body.params) as { out_trade_no?: string }
      if (params.out_trade_no !== undefined) {
        const list = control.afdianOrderStatus === 'unpaid'
          ? [{ out_trade_no: params.out_trade_no, user_id: 'u-1', total_amount: '10.00', status: 1, remark: 'unpaid', create_time: 1_760_000_200 }]
          : [{ out_trade_no: params.out_trade_no, user_id: 'u-1', total_amount: '15.00', status: 2, remark: '支持开源', create_time: 1_760_000_200 }]
        return new MiniflareResponse(JSON.stringify({ ec: 200, data: { list } }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
      return new MiniflareResponse(
        JSON.stringify({ ec: 200, data: { list: control.afdianSyncOrders } }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    }

    if (request.url === 'https://afdian.com/api/open/query-sponsor') {
      control.afdianSponsorCalls += 1
      if (control.afdianSponsorMode === 'fail') {
        return new MiniflareResponse('timeout', { status: 504 })
      }
      return new MiniflareResponse(
        JSON.stringify({
          ec: 200,
          data: {
            list: [
              { user: { user_id: 'u-1', name: '爱发电用户' } },
              { user: { user_id: 'u-sync', name: '同步赞助者' } },
            ],
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    }

    return new MiniflareResponse('unmocked outbound URL', { status: 500 })
  })()
}

beforeAll(() => {
  // Bundle once per file; each test boots its own lightweight Miniflare sandbox against this output.
  bundleDir = buildWorkerBundle()
}, 30_000)

beforeEach(() => {
  const currentOutbound = createOutboundControl()
  outbound = currentOutbound
  const workerPath = path.join(bundleDir, 'worker.js')
  const options = convertV4MiniflareOptions({
    log: new Log(LogLevel.ERROR),
    workers: [
      {
        name: 'donations',
        compatibilityDate: WORKER_COMPATIBILITY_DATE,
        compatibilityFlags: [...WORKER_COMPATIBILITY_FLAGS],
        modulesRoot: bundleDir,
        modules: [{ type: 'ESModule', path: workerPath }],
        bindings: {
          ...SECRETS,
          ALLOWED_ORIGINS: `https://ws.ourworld.top,${ALLOWED_ORIGIN}`,
          DONATE_API_ORIGIN: DONATE_ORIGIN,
          DONATE_PUBLIC_ORIGIN: 'https://donate.ourworld.top',
          TRUSTED_PROXY_IPS: TRUSTED_PROXY_IP,
        },
        durableObjects: {
          DONATION_WALL: { className: 'DonationWall', useSQLite: true },
          SUPERSHARE_CODES: { className: 'SuperShareCodes', useSQLite: true },
        },
        outboundService: request => handleOutboundMock(currentOutbound, request),
      },
    ],
  })
  mf = new Miniflare(options)
})

afterEach(async () => {
  await mf?.dispose()
})

afterAll(() => {
  if (bundleDir) {
    rmSync(bundleDir, { recursive: true, force: true })
  }
})

type DispatchResponse = Awaited<ReturnType<Miniflare['dispatchFetch']>>

function postAfdianWebhook(
  outTradeNo: string,
  secret: string = SECRETS.AFDIAN_WEBHOOK_SECRET,
): Promise<DispatchResponse> {
  return mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/afdian/${secret}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ec: 200, data: { order: { out_trade_no: outTradeNo } } }),
  })
}

function postKofiWebhook(fields: Record<string, unknown>): Promise<DispatchResponse> {
  const body = new URLSearchParams({
    data: JSON.stringify({
      verification_token: SECRETS.KOFI_VERIFICATION_TOKEN,
      type: 'Donation',
      ...fields,
    }),
  }).toString()
  return mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/kofi`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body,
  })
}

async function loginAdmin(clientIp = '198.51.100.5', origin = DONATE_ORIGIN): Promise<{
  readonly response: DispatchResponse
  readonly setCookie: string
  readonly cookiePair: string
  readonly data: { authenticated: boolean; csrfToken: string }
}> {
  const response = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/login`, {
    method: 'POST',
    headers: {
      Origin: origin,
      'Content-Type': 'application/json',
      'CF-Connecting-IP': clientIp,
    },
    body: JSON.stringify({ password: SECRETS.DONATE_ADMIN_PASSWORD }),
  })
  const setCookie = response.headers.get('set-cookie') ?? ''
  const cookiePair = setCookie.split(';', 1)[0] ?? ''
  const data = await response.json() as { authenticated: boolean; csrfToken: string }
  return { response, setCookie, cookiePair, data }
}

async function fetchAdminDonations(cookiePair: string, query?: Record<string, string>): Promise<AdminDonationsPage> {
  const url = new URL('/v1/admin/donations', DONATE_ORIGIN)
  url.search = new URLSearchParams(query).toString()
  const response = await mf.dispatchFetch(url.href, { headers: { Cookie: cookiePair } })
  expect(response.status).toBe(200)
  return await response.json() as AdminDonationsPage
}

async function expectCheckoutVerificationRequired(): Promise<void> {
  const checkout = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-checkout`, {
    headers: { Origin: ALLOWED_ORIGIN },
  })
  expect(await checkout.json()).toEqual({
    turnstile: { siteKey: SECRETS.DONATE_TURNSTILE_SITE_KEY, action: 'donation_crypto_checkout' },
  })
  const unverified = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
    method: 'POST',
    headers: { Origin: ALLOWED_ORIGIN, 'Content-Type': 'application/json' },
    body: JSON.stringify({ amountUsd: '10' }),
  })
  expect(unverified.status).toBe(403)
  expect(outbound.nowPaymentsInvoiceCalls).toBe(0)
}

async function expectOverlongCheckoutTextRejected(): Promise<void> {
  for (const fields of [
    { displayName: '👍'.repeat(MAX_DISPLAY_NAME_CODEPOINTS + 1) },
    { message: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 10) + '13812345678' },
  ]) {
    const rejected = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'POST',
      headers: { Origin: ALLOWED_ORIGIN, 'Content-Type': 'application/json', 'CF-Connecting-IP': '203.0.113.10' },
      body: JSON.stringify({ amountUsd: '10', ...fields }),
    })
    expect(rejected.status).toBe(400)
    expect(await rejected.json()).toEqual({ error: 'invalid_wall_text' })
  }
  expect(outbound.nowPaymentsInvoiceCalls).toBe(0)
}

describe('windshare-donations Worker + SQLite DO HTTP integration', () => {
  it('handles crypto intent creation, NOWPayments IPN lifecycle, concurrent idempotency, and wall ETag caching', async () => {
    const initialWall = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)
    expect(initialWall.status).toBe(200)
    expect(initialWall.headers.get('access-control-allow-origin')).toBe('*')
    expect(initialWall.headers.get('cache-control')).toBe('public, max-age=15, stale-while-revalidate=60')
    const initialEtag = initialWall.headers.get('etag')
    expect(initialEtag).toMatch(/^"wall-v0-[0-9a-f]{16}"$/)

    const cachedWall = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
      headers: { 'If-None-Match': initialEtag ?? '' },
    })
    expect(cachedWall.status).toBe(304)

    // Disallowed origin rejected on preflight and POST.
    const badPreflight = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'OPTIONS',
      headers: { Origin: 'https://evil.example' },
    })
    expect(badPreflight.status).toBe(403)

    const goodPreflight = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'OPTIONS',
      headers: { Origin: ALLOWED_ORIGIN },
    })
    expect(goodPreflight.status).toBe(204)
    expect(goodPreflight.headers.get('access-control-allow-origin')).toBe(ALLOWED_ORIGIN)

    // Oversized body (> 8 KiB) rejected with 413.
    const oversized = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'POST',
      headers: { Origin: ALLOWED_ORIGIN, 'Content-Type': 'application/json' },
      body: JSON.stringify({ amountUsd: '10', message: 'a'.repeat(9000) }),
    })
    expect(oversized.status).toBe(413)

    await expectOverlongCheckoutTextRejected()

    await expectCheckoutVerificationRequired()

    // Valid crypto checkout intent calls NOWPayments /v1/invoice.
    const intentRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'POST',
      headers: {
        Origin: ALLOWED_ORIGIN,
        'Content-Type': 'application/json; charset=utf-8',
        'CF-Connecting-IP': '203.0.113.10',
      },
      body: JSON.stringify({
        turnstileToken: 'checkout-proof',
        displayName: 'Crypto Fan',
        message: 'Keep shipping!',
        amountUsd: '10',
      }),
    })
    expect(intentRes.status).toBe(201)
    const intentData = await intentRes.json() as { intentId: string; invoiceUrl: string }
    expect(intentData.invoiceUrl).toContain(intentData.intentId)
    expect(outbound.nowPaymentsInvoiceCalls).toBe(1)

    // Intermediate partially_paid IPN is ignored (HTTP 200, not published).
    const partialPayload = {
      payment_id: 555001,
      payment_status: 'partially_paid',
      order_id: intentData.intentId,
      price_amount: 10,
      price_currency: 'usd',
    }
    const partialRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/nowpayments`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'x-nowpayments-sig': computeNowPaymentsSignature(partialPayload, SECRETS.NOWPAYMENTS_IPN_SECRET),
      },
      body: JSON.stringify(partialPayload),
    })
    expect(partialRes.status).toBe(200)

    // Concurrent duplicate finished IPNs commit exactly once.
    const finishedPayload = {
      payment_id: 555002,
      payment_status: 'finished',
      order_id: intentData.intentId,
      price_amount: 10,
      price_currency: 'usd',
    }
    const finishedSig = computeNowPaymentsSignature(finishedPayload, SECRETS.NOWPAYMENTS_IPN_SECRET)
    const concurrentResults = await Promise.all([
      mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/nowpayments`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'x-nowpayments-sig': finishedSig },
        body: JSON.stringify(finishedPayload),
      }),
      mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/nowpayments`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'x-nowpayments-sig': finishedSig },
        body: JSON.stringify(finishedPayload),
      }),
    ])
    expect(concurrentResults.map(r => r.status)).toEqual([200, 200])

    // Missing/expired order_id still commits as anonymous instead of dropping real funds.
    const orphanPayload = {
      payment_id: 555003,
      payment_status: 'finished',
      order_id: 'expired-or-missing-intent',
      price_amount: 12.5,
      price_currency: 'usd',
    }
    const orphanRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/webhooks/nowpayments`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'x-nowpayments-sig': computeNowPaymentsSignature(orphanPayload, SECRETS.NOWPAYMENTS_IPN_SECRET),
      },
      body: JSON.stringify(orphanPayload),
    })
    expect(orphanRes.status).toBe(200)

    const updatedWallRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
      headers: { 'If-None-Match': initialEtag ?? '' },
    })
    expect(updatedWallRes.status).toBe(200)
    expect(updatedWallRes.headers.get('etag')).not.toBe(initialEtag)
    const updatedWall = await updatedWallRes.json() as PublicWallResponse
    expect(updatedWall.entries).toHaveLength(2)
    expect(updatedWall.entries.some(e => e.displayName === 'Crypto Fan' && e.message === 'Keep shipping!')).toBe(true)
    expect(updatedWall.entries.some(e => e.displayName === null && e.amountMinor === 1250)).toBe(true)
  })

  it('handles Afdian retries, sponsor fallback, dedup short-circuit, and Ko-fi privacy rules', async () => {
    // Wrong Afdian secret -> 403.
    const badSecret = await postAfdianWebhook('AF-1', 'wrong-secret')
    expect(badSecret.status).toBe(403)

    // Transient query-order error -> 502 so Afdian retries (not ec: 200).
    outbound.afdianOrderStatus = 'transient_error'
    const transient = await postAfdianWebhook('AF-1')
    expect(transient.status).toBe(502)

    // Verified paid order succeeds even when query-sponsor fails (degrades to anonymous).
    outbound.afdianOrderStatus = 'ok'
    outbound.afdianSponsorMode = 'fail'
    const callsBeforeCommit = outbound.afdianOrderCalls
    const afdianOk = await postAfdianWebhook('AF-1')
    expect(afdianOk.status).toBe(200)
    expect(await afdianOk.json()).toEqual({ ec: 200, em: '' })
    expect(outbound.afdianOrderCalls).toBe(callsBeforeCommit + 1)

    // Replay of already-committed order short-circuits before calling query-order again.
    const afdianReplay = await postAfdianWebhook('AF-1')
    expect(afdianReplay.status).toBe(200)
    expect(await afdianReplay.json()).toEqual({ ec: 200, em: '' })
    expect(outbound.afdianOrderCalls).toBe(callsBeforeCommit + 1)

    // Ko-fi private donation stays off public wall and strips PII.
    const kofiRes = await postKofiWebhook({
      kofi_transaction_id: 'KOFI-PRIV-1',
      amount: '25.00',
      currency: 'USD',
      is_public: false,
      from_name: 'Hidden Person',
      message: 'Top secret message',
      email: 'hidden@example.com',
    })
    expect(kofiRes.status).toBe(200)

    const phoneDonation = await postKofiWebhook({
      kofi_transaction_id: 'KOFI-REVIEW-1',
      amount: '100.00',
      currency: 'USD',
      is_public: true,
      from_name: 'émi\u200Dle',
      message: '联系电话①138 1234 5678',
    })
    expect(phoneDonation.status).toBe(200)

    // Ko-fi zero-decimal currency with ".00" string amount commits with exact minor units.
    const kofiJpyRes = await postKofiWebhook({
      kofi_transaction_id: 'KOFI-JPY-1',
      amount: '500.00',
      currency: 'JPY',
      is_public: true,
      from_name: 'Taro',
      message: '応援しています',
    })
    expect(kofiJpyRes.status).toBe(200)

    const wall = await (await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)).json() as PublicWallResponse
    expect(wall.entries).toHaveLength(1)
    expect(wall.entries.some(e => e.provider === 'afdian' && e.message === '支持开源' && e.displayName === null)).toBe(true)
    expect(wall.entries.some(e => e.provider === 'kofi')).toBe(false)
    expect(wall.topSupporters).toEqual(wall.entries)

    const { response: loginRes, cookiePair } = await loginAdmin()
    expect(loginRes.status).toBe(200)
    const reviewPage = await fetchAdminDonations(cookiePair, { visibility: 'pending_review', q: 'ÉMILE' })
    expect(reviewPage.items).toMatchObject([{
      externalId: 'KOFI-REVIEW-1',
      displayName: 'émi\u200Dle',
      visibility: { kind: 'pending_review', reason: 'pii_detected' },
    }])

    const listData = await fetchAdminDonations(cookiePair)
    expect(listData.items.find((item: DonationRecord) => item.externalId === 'AF-1')).toMatchObject({
      displayName: null,
      donatedAt: 1_760_000_200,
    })
    expect(listData.items.find((item: DonationRecord) => item.externalId === 'KOFI-PRIV-1')).toMatchObject({
      displayName: null,
      message: null,
      visibility: { kind: 'private_donor' },
    })
    expect(listData.items.find((item: DonationRecord) => item.externalId === 'KOFI-JPY-1')).toMatchObject({
      amountMinor: 500,
      currency: 'JPY',
      minorDigits: 0,
      displayName: 'Taro',
      visibility: { kind: 'pending_review', reason: 'unsupported_currency' },
    })
  })

  it('enforces admin auth, CSRF, sync-afdian, moderation transitions, config updates, and logout revocation', async () => {
    // Seed an existing Afdian donation (for sync dedup & ordering) and a private Ko-fi donation (for 409 guard).
    expect((await postAfdianWebhook('AF-1')).status).toBe(200)
    expect((await postKofiWebhook({
      kofi_transaction_id: 'KOFI-PRIV-1',
      amount: '25.00',
      currency: 'USD',
      is_public: false,
      from_name: 'Hidden Person',
      message: 'Top secret message',
      email: 'hidden@example.com',
    })).status).toBe(200)

    const adminHtml = await mf.dispatchFetch(`${DONATE_ORIGIN}/admin`)
    expect(adminHtml.status).toBe(200)
    expect(adminHtml.headers.get('cache-control')).toBe('no-store')
    expect(adminHtml.headers.get('content-security-policy')).toContain("script-src 'self'")

    // Unauthenticated API access rejected.
    expect((await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations`)).status).toBe(401)

    // Cross-origin login rejected.
    const crossOriginLogin = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/login`, {
      method: 'POST',
      headers: { Origin: 'https://evil.example', 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: SECRETS.DONATE_ADMIN_PASSWORD }),
    })
    expect(crossOriginLogin.status).toBe(403)

    // Wrong password rejected.
    const badLogin = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/login`, {
      method: 'POST',
      headers: {
        Origin: DONATE_ORIGIN,
        'Content-Type': 'application/json',
        'CF-Connecting-IP': '198.51.100.5',
      },
      body: JSON.stringify({ password: `${SECRETS.DONATE_ADMIN_PASSWORD}-mismatch` }),
    })
    expect(badLogin.status).toBe(401)

    // Successful login issues a __Host- HttpOnly Secure SameSite=Strict cookie + CSRF token.
    const { response: loginRes, setCookie, cookiePair, data: loginData } = await loginAdmin()
    expect(loginRes.status).toBe(200)
    expect(setCookie).toMatch(/^__Host-windshare_donate_admin=[^;]+; HttpOnly; Secure; SameSite=Strict; Path=\/; Max-Age=\d+$/)
    expect(loginData.authenticated).toBe(true)

    // Session endpoint restores CSRF after page reload.
    const sessionRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/session`, {
      headers: { Cookie: cookiePair },
    })
    expect(sessionRes.status).toBe(200)
    const sessionData = await sessionRes.json() as { csrfToken: string }
    expect(sessionData.csrfToken).toBe(loginData.csrfToken)

    // Mutating request without CSRF token rejected with 403.
    const noCsrf = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations/sync-afdian`, {
      method: 'POST',
      headers: { Origin: DONATE_ORIGIN, Cookie: cookiePair },
    })
    expect(noCsrf.status).toBe(403)

    // One-click Afdian sync imports new paid orders and skips already-existing ones.
    outbound.afdianSyncOrders = [
      { out_trade_no: 'AF-1', user_id: 'u-1', total_amount: '15.00', status: 2, remark: 'duplicate', create_time: 1_760_000_200 },
      { out_trade_no: 'AF-SYNC-2', user_id: 'u-sync', total_amount: '20.00', status: 2, remark: '补录感谢', create_time: 1_760_000_100 },
      { out_trade_no: 'AF-UNPAID', user_id: 'u-sync', total_amount: '20.00', status: 1, remark: 'pending', create_time: 1_760_000_050 },
    ]
    const sponsorCallsBeforeSync = outbound.afdianSponsorCalls
    const syncRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations/sync-afdian`, {
      method: 'POST',
      headers: {
        Origin: DONATE_ORIGIN,
        Cookie: cookiePair,
        'X-CSRF-Token': loginData.csrfToken,
      },
    })
    expect(syncRes.status).toBe(200)
    expect(await syncRes.json()).toEqual({ fetched: 3, paid: 2, committed: 1, deduplicated: 1, deferred: 0 })
    expect(outbound.afdianSponsorCalls).toBe(sponsorCallsBeforeSync + 1)

    // Re-running sync with zero new orders short-circuits via DO batch dedup with zero sponsor lookups.
    const replaySyncRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations/sync-afdian`, {
      method: 'POST',
      headers: {
        Origin: DONATE_ORIGIN,
        Cookie: cookiePair,
        'X-CSRF-Token': loginData.csrfToken,
      },
    })
    expect(replaySyncRes.status).toBe(200)
    expect(await replaySyncRes.json()).toEqual({ fetched: 3, paid: 2, committed: 0, deduplicated: 2, deferred: 0 })
    expect(outbound.afdianSponsorCalls).toBe(sponsorCallsBeforeSync + 1)

    // Fetch admin list and verify private_donor cannot be approved (409), while published can hide/restore.
    const listData = await fetchAdminDonations(cookiePair)
    const privateItem = listData.items.find((item: DonationRecord) => item.externalId === 'KOFI-PRIV-1')
    const syncedItem = listData.items.find((item: DonationRecord) => item.externalId === 'AF-SYNC-2')
    const webhookAfdianItem = listData.items.find((item: DonationRecord) => item.externalId === 'AF-1')
    expect(privateItem).toBeDefined()
    expect(syncedItem).toMatchObject({ displayName: '同步赞助者', donatedAt: 1_760_000_100 })
    expect(webhookAfdianItem?.donatedAt).toBe(1_760_000_200)

    const privateApprove = await mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations/${privateItem?.id}/visibility`,
      {
        method: 'POST',
        headers: {
          Origin: DONATE_ORIGIN,
          Cookie: cookiePair,
          'X-CSRF-Token': loginData.csrfToken,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({ action: 'approve' }),
      },
    )
    expect(privateApprove.status).toBe(409)

    const hideRes = await mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations/${syncedItem?.id}/visibility`,
      {
        method: 'POST',
        headers: {
          Origin: DONATE_ORIGIN,
          Cookie: cookiePair,
          'X-CSRF-Token': loginData.csrfToken,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({ action: 'hide', reason: 'temporary test' }),
      },
    )
    expect(hideRes.status).toBe(200)
    const wallAfterHide = await (await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)).json() as PublicWallResponse
    expect(wallAfterHide.entries.some(e => e.id === syncedItem?.id)).toBe(false)

    const restoreRes = await mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations/${syncedItem?.id}/visibility`,
      {
        method: 'POST',
        headers: {
          Origin: DONATE_ORIGIN,
          Cookie: cookiePair,
          'X-CSRF-Token': loginData.csrfToken,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({ action: 'restore' }),
      },
    )
    expect(restoreRes.status).toBe(200)
    const wallAfterRestore = await (await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)).json() as PublicWallResponse
    expect(wallAfterRestore.entries.map(e => e.id)).toEqual([webhookAfdianItem?.id, syncedItem?.id])

    // Pause Crypto checkout via config patch and verify 503 enforcement.
    const patchRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations/config`, {
      method: 'PATCH',
      headers: {
        Origin: DONATE_ORIGIN,
        Cookie: cookiePair,
        'X-CSRF-Token': loginData.csrfToken,
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({ cryptoCheckoutPaused: true, requireManualReview: true }),
    })
    expect(patchRes.status).toBe(200)

    const pausedIntent = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/crypto-intents`, {
      method: 'POST',
      headers: { Origin: ALLOWED_ORIGIN, 'Content-Type': 'application/json' },
      body: JSON.stringify({ amountUsd: '10', turnstileToken: 'checkout-proof' }),
    })
    expect(pausedIntent.status).toBe(503)
    expect(await pausedIntent.json()).toEqual({ error: 'crypto_checkout_paused' })

    // Logout immediately revokes session in SQLite.
    const logoutRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/logout`, {
      method: 'POST',
      headers: {
        Origin: DONATE_ORIGIN,
        Cookie: cookiePair,
        'X-CSRF-Token': loginData.csrfToken,
      },
    })
    expect(logoutRes.status).toBe(200)
    expect(logoutRes.headers.get('set-cookie')).toBe('__Host-windshare_donate_admin=; HttpOnly; Secure; SameSite=Strict; Path=/; Max-Age=0')

    const afterLogout = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/session`, {
      headers: { Cookie: cookiePair },
    })
    expect(afterLogout.status).toBe(401)
  })
})

describe('admin manual donations and all-time Top 3 integration', () => {
  it('supports authenticated manual donations, duplicate rejection, and live Top 3 updates', async () => {
    // Unauthenticated POST is rejected.
    const unauthRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations`, {
      method: 'POST',
      headers: { Origin: DONATE_ORIGIN, 'Content-Type': 'application/json' },
      body: JSON.stringify({ amount: '50', currency: 'USD' }),
    })
    expect(unauthRes.status).toBe(401)

    const { cookiePair, data: loginData } = await loginAdmin('198.51.100.19')

    // Missing CSRF token rejected with 403.
    const noCsrfRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations`, {
      method: 'POST',
      headers: { Origin: DONATE_ORIGIN, Cookie: cookiePair, 'Content-Type': 'application/json' },
      body: JSON.stringify({ amount: '50', currency: 'USD' }),
    })
    expect(noCsrfRes.status).toBe(403)

    const authedHeaders = {
      Origin: DONATE_ORIGIN,
      Cookie: cookiePair,
      'X-CSRF-Token': loginData.csrfToken,
      'Content-Type': 'application/json',
    }

    // Invalid amount rejected with 400.
    const badAmount = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/admin/donations`, {
      method: 'POST',
      headers: authedHeaders,
      body: JSON.stringify({ amount: '-5', currency: 'USD' }),
    })
    expect(badAmount.status).toBe(400)
    expect(await badAmount.json()).toEqual({ error: 'invalid_amount' })

    const wallBefore = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)
    const etagBefore = wallBefore.headers.get('etag')

    // Create 4 manual/mixed-currency donations to verify Top 3 selection and ranking order.
    const createManual = (
      payload: Record<string, unknown>,
      idempotencyKey?: string,
    ) => mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations`,
      {
        method: 'POST',
        headers: idempotencyKey === undefined
          ? authedHeaders
          : { ...authedHeaders, 'Idempotency-Key': idempotencyKey },
        body: JSON.stringify(payload),
      },
    )

    const firstRes = await createManual({
      amount: '888',
      currency: 'CNY',
      provider: 'afdian',
      displayName: '林深见鹿',
      message: '支持 WindShare',
      externalId: 'MANUAL-CNY-888',
      donatedAt: 1_760_000_100,
    })
    expect(firstRes.status).toBe(201)
    const firstCreated = await firstRes.json() as { record: DonationRecord }
    expect(firstCreated.record.visibility).toEqual({ kind: 'published' })

    // Duplicate externalId on same provider returns 409.
    const dupRes = await createManual({
      amount: '888',
      currency: 'CNY',
      provider: 'afdian',
      externalId: 'MANUAL-CNY-888',
    })
    expect(dupRes.status).toBe(409)
    expect(await dupRes.json()).toEqual({ error: 'duplicate_external_id' })

    const secondPayload = {
      amount: '200',
      currency: 'USD',
      displayName: 'Direct Patron',
      message: 'USDT direct transfer',
      donatedAt: 1_760_000_200,
    }
    const secondRes = await createManual(secondPayload, 'manual-direct-patron-1')
    expect(secondRes.status).toBe(201)
    const secondCreated = await secondRes.json() as { record: DonationRecord }
    expect(secondCreated.record.provider).toBe('direct')
    expect(secondCreated.record.externalId.startsWith('manual_')).toBe(true)

    // Retrying the same blank-externalId submission with the same Idempotency-Key replays the original record.
    const secondReplay = await createManual(secondPayload, 'manual-direct-patron-1')
    expect(secondReplay.status).toBe(200)
    const replayedData = await secondReplay.json() as { record: DonationRecord }
    expect(replayedData.record).toEqual(secondCreated.record)

    // Reusing the same Idempotency-Key with edited fields fails explicitly with 409.
    const secondConflict = await createManual(
      { ...secondPayload, amount: '250' },
      'manual-direct-patron-1',
    )
    expect(secondConflict.status).toBe(409)
    expect(await secondConflict.json()).toEqual({ error: 'idempotency_key_conflict' })

    expect((await createManual({
      amount: '50',
      currency: 'EUR',
      displayName: 'Euro Friend',
      donatedAt: 1_760_000_300,
    })).status).toBe(201)

    expect((await createManual({
      amount: '15',
      currency: 'USD',
      displayName: 'Small Supporter',
      donatedAt: 1_760_000_400,
    })).status).toBe(201)

    const wallRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)
    expect(wallRes.status).toBe(200)
    expect(wallRes.headers.get('etag')).not.toBe(etagBefore)
    const wall = await wallRes.json() as PublicWallResponse
    expect(wall.entries).toHaveLength(4)
    expect(wall.topSupporters.map(e => e.displayName)).toEqual([
      'Direct Patron',
      '林深见鹿',
      'Euro Friend',
    ])

    // Hiding #1 promotes #4 into Top 3; restoring puts #1 back on top.
    expect((await mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations/${secondCreated.record.id}/visibility`,
      { method: 'POST', headers: authedHeaders, body: JSON.stringify({ action: 'hide', reason: 'audit' }) },
    )).status).toBe(200)

    const wallAfterHide = await (await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)).json() as PublicWallResponse
    expect(wallAfterHide.topSupporters.map(e => e.displayName)).toEqual([
      '林深见鹿',
      'Euro Friend',
      'Small Supporter',
    ])

    expect((await mf.dispatchFetch(
      `${DONATE_ORIGIN}/v1/admin/donations/${secondCreated.record.id}/visibility`,
      { method: 'POST', headers: authedHeaders, body: JSON.stringify({ action: 'restore' }) },
    )).status).toBe(200)

    const wallAfterRestore = await (await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)).json() as PublicWallResponse
    expect(wallAfterRestore.topSupporters.map(e => e.displayName)).toEqual([
      'Direct Patron',
      '林深见鹿',
      'Euro Friend',
    ])

    // Reopening the dialog generates a new Idempotency-Key so identical amount/fields create a distinct donation.
    const secondDistinctRes = await createManual(secondPayload, 'manual-direct-patron-2')
    expect(secondDistinctRes.status).toBe(201)
    const secondDistinct = await secondDistinctRes.json() as { record: DonationRecord }
    expect(secondDistinct.record.id).not.toBe(secondCreated.record.id)
    expect(secondDistinct.record.externalId).not.toBe(secondCreated.record.externalId)

    // A manually published Ko-fi entry is redacted and removed from wall/Top 3 once a verified private webhook arrives.
    const manualKofiRes = await createManual({
      amount: '500',
      currency: 'USD',
      provider: 'kofi',
      displayName: 'Private Ko-fi Donor',
      message: 'Private note accidentally entered manually',
      externalId: 'KOFI-MANUAL-PRIV-1',
      donatedAt: 1_760_000_500,
    })
    expect(manualKofiRes.status).toBe(201)
    const wallWithManualKofiRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)
    const etagWithManualKofi = wallWithManualKofiRes.headers.get('etag') ?? ''
    const wallWithManualKofi = await wallWithManualKofiRes.json() as PublicWallResponse
    expect(wallWithManualKofi.topSupporters[0]?.displayName).toBe('Private Ko-fi Donor')

    const privateWebhookRes = await postKofiWebhook({
      kofi_transaction_id: 'KOFI-MANUAL-PRIV-1',
      amount: '500.00',
      currency: 'USD',
      is_public: false,
      from_name: 'Private Ko-fi Donor',
      message: 'Private note',
    })
    expect(privateWebhookRes.status).toBe(200)

    const wallAfterRedactRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
      headers: { 'If-None-Match': etagWithManualKofi },
    })
    expect(wallAfterRedactRes.status).toBe(200)
    expect(wallAfterRedactRes.headers.get('etag')).not.toBe(etagWithManualKofi)
    const wallAfterRedact = await wallAfterRedactRes.json() as PublicWallResponse
    expect(wallAfterRedact.entries.some(e => e.displayName === 'Private Ko-fi Donor')).toBe(false)
    expect(wallAfterRedact.topSupporters[0]?.displayName).toBe('Direct Patron')
  })
})

describe('windshare-donations public wall ETag cache validation', () => {
  it('returns 200 with topSupporters when revalidating a legacy version-only ETag at the same wall version', async () => {
    const emptyRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
      headers: { 'If-None-Match': '"wall-v0"' },
    })
    expect(emptyRes.status).toBe(200)
    expect(emptyRes.headers.get('etag')).toMatch(/^"wall-v0-[0-9a-f]{16}"$/)

    const webhookRes = await postKofiWebhook({
      kofi_transaction_id: 'KOFI-ETAG-1',
      amount: '25.00',
      currency: 'USD',
      is_public: true,
      from_name: 'Rank Supporter',
      message: 'Great work!',
    })
    expect(webhookRes.status).toBe(200)

    const freshRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`)
    expect(freshRes.status).toBe(200)
    const currentEtag = freshRes.headers.get('etag') ?? ''
    const freshWall = await freshRes.json() as PublicWallResponse
    expect(currentEtag).toMatch(new RegExp(`^"wall-v${freshWall.version}-[0-9a-f]{16}"$`))
    expect(freshWall.topSupporters.map(e => e.displayName)).toEqual(['Rank Supporter'])

    // Same wall version with the pre-ranking version-only ETag (strong or weak) must return 200.
    for (const legacyTag of [`"wall-v${freshWall.version}"`, `W/"wall-v${freshWall.version}"`]) {
      const legacyRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
        headers: { 'If-None-Match': legacyTag },
      })
      expect(legacyRes.status).toBe(200)
      expect(legacyRes.headers.get('etag')).toBe(currentEtag)
      const legacyBody = await legacyRes.json() as PublicWallResponse
      expect(legacyBody.topSupporters).toEqual(freshWall.topSupporters)
    }

    // Revalidating with the current content-hashed ETag (strong or edge-weakened) still returns 304.
    for (const validTag of [currentEtag, `W/${currentEtag}`]) {
      const cachedRes = await mf.dispatchFetch(`${DONATE_ORIGIN}/v1/donations/wall`, {
        headers: { 'If-None-Match': validTag },
      })
      expect(cachedRes.status).toBe(304)
      expect(cachedRes.headers.get('etag')).toBe(currentEtag)
    }
  })
})

it('creates and revokes authenticated batches, serializing concurrent public redemptions in SQLite', async () => {
  const origin = 'https://donate.ourworld.top'
  const root = DONATE_ORIGIN + '/v1/admin/supershare/'
  const { cookiePair, data } = await loginAdmin(undefined, origin)
  const headers = { Origin: origin, Cookie: cookiePair, 'Content-Type': 'application/json', 'X-CSRF-Token': data.csrfToken }
  const post = (path: string, body: unknown, extra = {}) => mf.dispatchFetch(root + path, {
    method: 'POST', headers: { ...headers, ...extra }, body: JSON.stringify(body),
  })
  const get = (path: string) => mf.dispatchFetch(root + path, { headers })
  const input = { plan: 'long_term', count: 3, max_uses: 2 }
  expect((await mf.dispatchFetch(root + 'batches')).status).toBe(401)
  expect((await post('codes', input, { Origin: ALLOWED_ORIGIN })).status).toBe(403)
  expect((await post('codes', input, { 'X-CSRF-Token': '' })).status).toBe(403)
  for (const bad of [{ count: 101 }, { max_uses: 100001 }, { expires_at: 1 }, { plan: 'year' }, { note: 'x'.repeat(201) }]) {
    expect((await post('codes', { ...input, ...bad })).status).toBe(400)
  }
  const { batch, codes } = await (await post('codes', input)).json() as CreatedCodes
  const redeem = (code: string, key: string, extraHeaders: Record<string, string> = {}) => mf.dispatchFetch(DONATE_ORIGIN + '/v1/supershare/redeem', {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key, ...extraHeaders }, body: JSON.stringify({ code }),
  })
  const keyA = 'a'.repeat(32)
  const keyB = 'b'.repeat(32)
  const keyC = 'c'.repeat(32)
  expect((await redeem(codes[0]!, 'a')).status).toBe(400)
  const same = await Promise.all([keyA.toUpperCase(), keyA].map(key => redeem(codes[0]!, key)))
  for (const response of same) expect(await response.json()).toEqual({ plan: 'long_term' })
  const different = await Promise.all([keyB, keyC].map(key => redeem(codes[0]!, key)))
  expect(different.map(response => response.status).sort()).toEqual([200, 400])
  const batches = await (await get('batches')).json() as CodePage<CodeBatch>
  expect(batches.items[0]?.total_used_count).toBe(2)
  const detail = 'batches/' + batch.id + '/codes'
  expect((await get('batches?after=bad')).status).toBe(400)
  expect((await get(detail + '?after=bad')).status).toBe(400)
  const page = await (await get(detail)).json() as CodePage<CodePreview>
  expect(page.items[0]?.used_count).toBe(2)
  expect((await post('revoke', { code_id: page.items[1]!.id })).status).toBe(200)
  expect((await post('revoke', { code_id: page.items[1]!.id })).status).toBe(200)
  const invalid = { error: 'supershare_code_invalid' }
  expect(await (await redeem(codes[1]!, keyA)).json()).toEqual(invalid)
  // Verify TRUSTED_PROXY_IPS end-to-end inside workerd: missing/bad forwarded IP fails closed,
  // while a valid forwarded client IP redeems cleanly through the isolated SuperShareCodes DO.
  const missingForwarded = await redeem(codes[2]!, keyA, { 'CF-Connecting-IP': TRUSTED_PROXY_IP })
  expect(missingForwarded.status).toBe(503)
  expect(await missingForwarded.json()).toEqual({ error: 'proxy_source_missing' })
  const badForwarded = await redeem(codes[2]!, keyA, {
    'CF-Connecting-IP': TRUSTED_PROXY_IP,
    'X-Windshare-Source-Ip': 'not-an-ip',
  })
  expect(badForwarded.status).toBe(400)
  expect(await badForwarded.json()).toEqual({ error: 'invalid_source_address' })
  const proxiedOk = await redeem(codes[2]!, keyA, {
    'CF-Connecting-IP': TRUSTED_PROXY_IP,
    'X-Windshare-Source-Ip': '2001:db8:2::1',
  })
  expect(proxiedOk.status).toBe(200)
  expect(await proxiedOk.json()).toEqual({ plan: 'long_term' })
  expect((await post('revoke', { batch_id: batch.id })).status).toBe(200)
  expect((await post('revoke', { batch_id: batch.id })).status).toBe(200)
  expect(await (await redeem(codes[0]!, keyA)).json()).toEqual(invalid)
  expect(await (await redeem(codes[2]!, keyA)).json()).toEqual(invalid)
  expect(await (await redeem('bad', keyA)).json()).toEqual(invalid)
})
