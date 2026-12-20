import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  DonateApiError,
  classifyCryptoIntentError,
  createCryptoIntent,
  fetchCheckoutConfig,
  fetchDonationWall,
  parseCryptoIntentResponse,
  parsePublicWallResponse,
} from '../../src/ui/donate/api'

describe('donate API request signal composition', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('aborts createCryptoIntent when either the caller signal or timeout fires', async () => {
    const timeoutController = new AbortController()
    const timeoutSpy = vi.spyOn(AbortSignal, 'timeout').mockReturnValue(timeoutController.signal)
    let capturedSignal: AbortSignal | undefined
    vi.spyOn(globalThis, 'fetch').mockImplementation((_input, init) => {
      capturedSignal = init?.signal ?? undefined
      return new Promise<Response>((_resolve, reject) => {
        capturedSignal?.addEventListener('abort', () => {
          reject(capturedSignal?.reason ?? new DOMException('Aborted', 'AbortError'))
        }, { once: true })
      })
    })

    const caller = new AbortController()
    const pending = createCryptoIntent(
      { displayName: null, message: null, amountUsd: '10' },
      caller.signal,
    )
    expect(timeoutSpy).toHaveBeenCalledWith(10_000)
    expect(capturedSignal).toBeDefined()
    expect(capturedSignal?.aborted).toBe(false)

    // Firing the timeout aborts the combined fetch signal without marking the caller cancelled.
    timeoutController.abort(new DOMException('Timed out', 'TimeoutError'))
    await expect(pending).rejects.toThrow('Timed out')
    expect(capturedSignal?.aborted).toBe(true)
    expect(caller.signal.aborted).toBe(false)
  })

  it('aborts createCryptoIntent and fetchDonationWall immediately when caller cancels', async () => {
    const timeoutController = new AbortController()
    vi.spyOn(AbortSignal, 'timeout').mockReturnValue(timeoutController.signal)
    const capturedSignals: Array<AbortSignal | undefined> = []
    vi.spyOn(globalThis, 'fetch').mockImplementation((_input, init) => {
      const signal = init?.signal ?? undefined
      capturedSignals.push(signal)
      return new Promise<Response>((_resolve, reject) => {
        signal?.addEventListener('abort', () => {
          reject(signal.reason ?? new DOMException('Aborted', 'AbortError'))
        }, { once: true })
      })
    })

    const intentCaller = new AbortController()
    const intentPending = createCryptoIntent(
      { displayName: 'Alice', message: 'Thanks', amountUsd: '25' },
      intentCaller.signal,
    )
    intentCaller.abort(new DOMException('Unmounted', 'AbortError'))
    await expect(intentPending).rejects.toThrow('Unmounted')
    expect(capturedSignals[0]?.aborted).toBe(true)

    const wallCaller = new AbortController()
    const wallPending = fetchDonationWall({ signal: wallCaller.signal })
    wallCaller.abort(new DOMException('Cancelled', 'AbortError'))
    await expect(wallPending).rejects.toThrow('Cancelled')
    expect(capturedSignals[1]?.aborted).toBe(true)
  })
})

describe('donate crypto intent response validation', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('accepts valid HTTPS checkout URLs without coupling to a single provider hostname', () => {
    expect(
      parseCryptoIntentResponse({
        intentId: 'intent-1',
        invoiceUrl: 'https://nowpayments.io/payment/?iid=123',
      }),
    ).toEqual({
      intentId: 'intent-1',
      invoiceUrl: 'https://nowpayments.io/payment/?iid=123',
    })

    expect(
      parseCryptoIntentResponse({
        intentId: 'intent-2',
        invoiceUrl: 'https://checkout.example/invoice/456',
      }),
    ).toEqual({
      intentId: 'intent-2',
      invoiceUrl: 'https://checkout.example/invoice/456',
    })
  })

  it('rejects missing fields, javascript: URLs, non-HTTPS schemes, credentials, and relative URLs', () => {
    const insecureHttpUrl = ['http', '//nowpayments.io/payment/?iid=1'].join(':')
    for (const malformed of [
      null,
      [],
      'not-an-object',
      {},
      { intentId: '   ', invoiceUrl: 'https://nowpayments.io/payment/?iid=1' },
      { intentId: 'intent-1' },
      { intentId: 'intent-1', invoiceUrl: '' },
      { intentId: 'intent-1', invoiceUrl: '/undefined' },
      { intentId: 'intent-1', invoiceUrl: 'javascript:alert(1)' },
      { intentId: 'intent-1', invoiceUrl: 'data:text/html,<script>alert(1)</script>' },
      { intentId: 'intent-1', invoiceUrl: insecureHttpUrl },
      { intentId: 'intent-1', invoiceUrl: 'https://user:pass@nowpayments.io/payment/?iid=1' },
    ]) {
      expect(parseCryptoIntentResponse(malformed)).toBeNull()
    }
  })

  it('throws DonateApiError(invalid_response) when createCryptoIntent receives unsafe or malformed 2xx payloads', async () => {
    const payload = { displayName: null, message: null, amountUsd: '10' }

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json({ intentId: 'intent-1', invoiceUrl: 'javascript:alert(1)' }, { status: 201 }),
    )
    await expect(createCryptoIntent(payload)).rejects.toMatchObject({
      name: 'DonateApiError',
      status: 201,
      code: 'invalid_response',
    })

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response('<html>proxy error</html>', { status: 200 }),
    )
    await expect(createCryptoIntent(payload)).rejects.toBeInstanceOf(DonateApiError)

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json({
        intentId: 'intent-ok',
        invoiceUrl: 'https://nowpayments.io/payment/?iid=ok',
      }, { status: 201 }),
    )
    await expect(createCryptoIntent(payload)).resolves.toEqual({
      intentId: 'intent-ok',
      invoiceUrl: 'https://nowpayments.io/payment/?iid=ok',
    })
  })
})

describe('donate public wall response validation', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  const validEntry = {
    id: 'don_1',
    provider: 'afdian',
    displayName: 'Alice',
    amountMinor: 1000,
    currency: 'CNY',
    minorDigits: 2,
    message: 'Keep going!',
    donatedAt: 1_700_000_000,
  }

  it('accepts valid wall payloads including topSupporters and forward-compatible unknown provider names', () => {
    const directEntry = {
      ...validEntry,
      id: 'don_direct',
      provider: 'direct',
      amountMinor: 10_000,
      currency: 'USD',
      message: 'Direct transfer',
    }
    const wall = {
      version: 3,
      entries: [
        validEntry,
        {
          ...validEntry,
          id: 'don_2',
          provider: 'github_sponsors',
          displayName: null,
          message: null,
        },
      ],
      topSupporters: [directEntry, validEntry],
    }

    expect(parsePublicWallResponse(wall)).toEqual(wall)

    // Omitting topSupporters falls back cleanly to an empty list during rolling deploys.
    expect(parsePublicWallResponse({ version: 1, entries: [validEntry] })).toEqual({
      version: 1,
      entries: [validEntry],
      topSupporters: [],
    })
  })

  it('rejects malformed envelopes, invalid entry fields, malformed topSupporters, and out-of-range Date timestamps', () => {
    const outOfDateRangeSeconds = 10_000_000_000_000
    for (const malformed of [
      null,
      [],
      'not-an-object',
      {},
      { version: 1 },
      { version: '1', entries: [] },
      { version: Number.NaN, entries: [] },
      { version: 1, entries: [], topSupporters: null },
      { version: 1, entries: [], topSupporters: 'not-an-array' },
      { version: 1, entries: [], topSupporters: [{ ...validEntry, amountMinor: -1 }] },
      { version: 1, entries: [null] },
      { version: 1, entries: [{ ...validEntry, id: '' }] },
      { version: 1, entries: [{ ...validEntry, provider: '   ' }] },
      { version: 1, entries: [{ ...validEntry, displayName: 123 }] },
      { version: 1, entries: [{ ...validEntry, amountMinor: -1 }] },
      { version: 1, entries: [{ ...validEntry, amountMinor: Number.NaN }] },
      { version: 1, entries: [{ ...validEntry, currency: '' }] },
      { version: 1, entries: [{ ...validEntry, minorDigits: Number.POSITIVE_INFINITY }] },
      { version: 1, entries: [{ ...validEntry, message: 42 }] },
      { version: 1, entries: [{ ...validEntry, donatedAt: '1700000000' }] },
      { version: 1, entries: [{ ...validEntry, donatedAt: Number.NaN }] },
      { version: 1, entries: [{ ...validEntry, donatedAt: Number.POSITIVE_INFINITY }] },
      { version: 1, entries: [{ ...validEntry, donatedAt: outOfDateRangeSeconds }] },
    ]) {
      expect(parsePublicWallResponse(malformed)).toBeNull()
    }
  })

  it('throws DonateApiError(invalid_response) when fetchDonationWall receives malformed 2xx payloads', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json({ version: 1, entries: [{ ...validEntry, donatedAt: 1e13 }] }, { status: 200 }),
    )
    await expect(fetchDonationWall()).rejects.toMatchObject({
      name: 'DonateApiError',
      status: 200,
      code: 'invalid_response',
    })

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response('<html>captive portal</html>', { status: 200 }),
    )
    await expect(fetchDonationWall()).rejects.toBeInstanceOf(DonateApiError)

    const validWall = { version: 2, entries: [validEntry], topSupporters: [validEntry] }
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json(validWall, { status: 200 }))
    await expect(fetchDonationWall()).resolves.toEqual(validWall)
  })

  it('extracts structured error codes on non-2xx responses and falls back to null on non-object bodies', async () => {
    const payload = { displayName: null, message: null, amountUsd: '10' }

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json({ error: 'rate_limited' }, { status: 429, headers: { 'Retry-After': '42' } }),
    )
    await expect(createCryptoIntent(payload)).rejects.toMatchObject({
      name: 'DonateApiError',
      status: 429,
      code: 'rate_limited',
    })

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json(null, { status: 503 }),
    )
    await expect(fetchDonationWall()).rejects.toMatchObject({
      name: 'DonateApiError',
      status: 503,
      code: null,
    })

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response('upstream gateway error', { status: 502 }),
    )
    await expect(fetchDonationWall()).rejects.toMatchObject({
      name: 'DonateApiError',
      status: 502,
      code: null,
    })
  })
})

describe('hosted checkout API contract', () => {
  afterEach(() => vi.restoreAllMocks())

  it('distinguishes disabled verification from malformed configuration', async () => {
    const signal = new AbortController().signal
    const turnstile = { siteKey: 'widget', action: 'donation_crypto_checkout' }
    const fetch = vi.spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(Response.json({ turnstile }))
      .mockResolvedValueOnce(Response.json({ turnstile: null }))
      .mockResolvedValueOnce(Response.json({ turnstile: { siteKey: 'widget' } }))
      .mockResolvedValueOnce(Response.json({}))
    await expect(fetchCheckoutConfig(signal)).resolves.toEqual({ turnstile })
    await expect(fetchCheckoutConfig(signal)).resolves.toEqual({ turnstile: null })
    await expect(fetchCheckoutConfig(signal)).rejects.toMatchObject({ code: 'invalid_response' })
    await expect(fetchCheckoutConfig(signal)).rejects.toMatchObject({ code: 'invalid_response' })
    expect(fetch.mock.calls[0]?.[1]?.body).toBeUndefined()
  })

  it('preserves a bounded server delay on 429 only, without automatically resubmitting an intent', async () => {
    const fetch = vi.spyOn(globalThis, 'fetch')
    const payload = { amountUsd: '25', displayName: null, message: null, turnstileToken: 'test-proof' }
    const cases = [
      [429, '12', 12], [429, '-1', null], [429, '0.5', null], [429, '1000000', null], [503, '20', null],
    ] as const
    for (const [status, header, expected] of cases) {
      fetch.mockResolvedValueOnce(new Response(null, { status, headers: { 'Retry-After': header } }))
      await expect(createCryptoIntent(payload)).rejects.toMatchObject({ status, retryAfterSeconds: expected })
    }
    expect(fetch).toHaveBeenCalledTimes(cases.length)
    expect(JSON.parse(String(fetch.mock.calls[0]?.[1]?.body))).toEqual(payload)
  })
})

describe('donate crypto intent error classification', () => {
  it('classifies paused and unconfigured backend codes as unavailable without catching generic 503s', () => {
    expect(classifyCryptoIntentError(new DonateApiError(503, 'crypto_checkout_paused'))).toBe('unavailable')
    expect(classifyCryptoIntentError(new DonateApiError(503, 'crypto_not_configured'))).toBe('unavailable')

    expect(classifyCryptoIntentError(new DonateApiError(503, null))).toBe('failed')
    expect(classifyCryptoIntentError(new DonateApiError(503, 'edge_overloaded'))).toBe('failed')
  })

  it('classifies rate limit, invalid amount, upstream, and non-API errors', () => {
    expect(classifyCryptoIntentError(new DonateApiError(403, 'verification_failed'))).toBe('verification_failed')
    expect(classifyCryptoIntentError(new DonateApiError(429, null))).toBe('rate_limited')
    expect(classifyCryptoIntentError(new DonateApiError(429, 'rate_limited'))).toBe('rate_limited')
    expect(classifyCryptoIntentError(new DonateApiError(400, 'invalid_amount'))).toBe('invalid_amount')
    expect(classifyCryptoIntentError(new DonateApiError(502, 'upstream_checkout_failed'))).toBe('failed')
    expect(classifyCryptoIntentError(new TypeError('Failed to fetch'))).toBe('failed')
    expect(classifyCryptoIntentError('unexpected')).toBe('failed')
  })
})
