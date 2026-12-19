import { randomBytes } from 'node:crypto'
import { describe, expect, it, vi } from 'vitest'
import {
  AdminApiClient,
  formatApiError,
  type AdminFetchFn,
  type AdminFetchResponse,
  type ManualDonationPayload,
} from '../admin-ui/src/api'
import { getCopy } from '../admin-ui/src/locales'
import type { DonationsEnv } from '../src/env'
import {
  ADMIN_SESSION_TTL_SECONDS,
  defaultDonationConfig,
  emptyVisibilityCounts,
  type BatchInput,
  type CodeBatch,
  type CodePreview,
  type DonationRecord,
} from '../src/model'
import { handleWorkerFetch } from '../src/router'
import {
  createInMemorySuperShareStoreWithDb,
  createInMemoryWallStore,
  createInMemoryWallStoreWithDb,
  createSuperShareNamespaceFromStore,
  createUnreachableSuperShareNamespace,
  createWallNamespaceFromStore,
} from './wall-harness'

const API_ORIGIN = 'https://donate.windshare.cc'

function makeSampleRecord(overrides: Partial<DonationRecord> = {}): DonationRecord {
  return {
    id: 'don_1',
    provider: 'direct',
    externalId: 'manual_ref_1',
    displayName: 'Alice',
    amountMinor: 2500,
    currency: 'USD',
    minorDigits: 2,
    message: 'Thanks!',
    visibility: { kind: 'published' },
    donatedAt: 1_700_000_000,
    ...overrides,
  }
}

function makeManualPayload(overrides: Partial<ManualDonationPayload> = {}): ManualDonationPayload {
  return {
    provider: 'direct',
    amount: '25',
    currency: 'USD',
    displayName: 'Alice',
    message: 'Thanks!',
    externalId: null,
    donatedAt: null,
    ...overrides,
  }
}

function makeMockResponse(options: {
  readonly ok: boolean
  readonly status: number
  readonly headers?: Record<string, string>
  readonly json: () => Promise<unknown>
}): AdminFetchResponse {
  const headers = new Headers(options.headers)
  return {
    ok: options.ok,
    status: options.status,
    headers,
    json: options.json,
  }
}

describe('AdminApiClient response validation and transport semantics', () => {
  it('rejects truncated, dropped, or malformed 201 manual-donation responses instead of fabricating {}', async () => {
    const expired = vi.fn()

    const droppedStreamClient = new AdminApiClient(expired, async () => makeMockResponse({
      ok: true,
      status: 201,
      json: () => Promise.reject(new TypeError('terminated')),
    }))
    const droppedResult = await droppedStreamClient.createManualDonation(makeManualPayload(), 'idem-drop-1')
    expect(droppedResult).toEqual({
      ok: false,
      status: 0,
      error: 'network_error',
      retryAfterSeconds: null,
    })

    const truncatedJsonClient = new AdminApiClient(expired, async () => makeMockResponse({
      ok: true,
      status: 201,
      json: () => Promise.reject(new SyntaxError('Unexpected end of JSON input')),
    }))
    const truncatedResult = await truncatedJsonClient.createManualDonation(makeManualPayload(), 'idem-trunc-1')
    expect(truncatedResult).toEqual({
      ok: false,
      status: 201,
      error: 'invalid_response',
      retryAfterSeconds: null,
    })

    const missingCountsClient = new AdminApiClient(expired, async () => makeMockResponse({
      ok: true,
      status: 201,
      json: async () => ({}),
    }))
    const missingCountsResult = await missingCountsClient.createManualDonation(makeManualPayload(), 'idem-empty-1')
    expect(missingCountsResult).toEqual({
      ok: false,
      status: 201,
      error: 'invalid_response',
      retryAfterSeconds: null,
    })

    expect(expired).not.toHaveBeenCalled()
  })

  it('allows idempotent retry against the real worker after a mid-body disconnect on HTTP 201', async () => {
    const store = createInMemoryWallStore()
    const adminPassword = randomBytes(16).toString('hex')
    let now = 1_700_000_000
    const env: DonationsEnv = {
      DONATION_WALL: createWallNamespaceFromStore(store),
      SUPERSHARE_CODES: createUnreachableSuperShareNamespace(),
      AFDIAN_USER_ID: 'creator',
      ALLOWED_ORIGINS: 'https://windshare.cc',
      DONATE_API_ORIGIN: API_ORIGIN,
      DONATE_ADMIN_PASSWORD: adminPassword,
    }

    let cookie = ''
    let dropFirstManualBody = true
    const observedIdempotencyKeys: Array<string | null> = []

    const workerFetch: AdminFetchFn = async (path, init) => {
      const headers = new Headers(init.headers)
      headers.set('Origin', API_ORIGIN)
      if (cookie.length > 0) headers.set('Cookie', cookie)
      if (path === '/v1/admin/donations' && init.method === 'POST') {
        observedIdempotencyKeys.push(headers.get('Idempotency-Key'))
      }

      const res = await handleWorkerFetch(
        new Request(`${API_ORIGIN}${path}`, {
          method: init.method,
          headers,
          ...(init.body === undefined ? {} : { body: init.body }),
        }),
        env,
        { nowSec: () => now },
      )
      const setCookie = res.headers.get('set-cookie')
      if (setCookie !== null) {
        cookie = setCookie.split(';', 1)[0] ?? ''
      }

      if (path === '/v1/admin/donations' && init.method === 'POST' && res.status === 201 && dropFirstManualBody) {
        dropFirstManualBody = false
        // Simulate connection closing after HTTP 201 headers arrive and part of the JSON body is lost.
        return makeMockResponse({
          ok: true,
          status: 201,
          json: () => Promise.reject(new SyntaxError('Unexpected end of JSON input')),
        })
      }

      return res
    }

    const client = new AdminApiClient(vi.fn(), workerFetch)
    const login = await client.login(adminPassword)
    expect(login.ok).toBe(true)
    if (!login.ok) throw new Error('expected login to succeed')
    expect(login.data.expiresInSeconds).toBe(ADMIN_SESSION_TTL_SECONDS)
    client.setCsrf(login.data.csrfToken)

    now += 45
    const session = await client.checkSession()
    expect(session.ok).toBe(true)
    if (!session.ok) throw new Error('expected session check to succeed')
    expect(session.data.expiresInSeconds).toBe(ADMIN_SESSION_TTL_SECONDS - 45)

    const payload = makeManualPayload()
    const key = '550e8400-e29b-41d4-a716-446655440015'

    const firstAttempt = await client.createManualDonation(payload, key)
    expect(firstAttempt).toEqual({
      ok: false,
      status: 201,
      error: 'invalid_response',
      retryAfterSeconds: null,
    })
    expect(store.listAdminDonations(null, 10).items).toHaveLength(1)

    now += 8
    const retryAttempt = await client.createManualDonation(payload, key)
    expect(retryAttempt).not.toBeNull()
    expect(retryAttempt?.ok).toBe(true)
    if (retryAttempt === null || !retryAttempt.ok) {
      throw new Error('expected idempotent retry to succeed')
    }
    expect(retryAttempt.status).toBe(200)
    expect(retryAttempt.data.counts.published).toBe(1)
    expect(retryAttempt.data.counts.pending_review).toBe(0)
    expect(store.listAdminDonations(null, 10).items).toHaveLength(1)
    expect(observedIdempotencyKeys).toEqual([key, key])
  })

  it('propagates AbortError during both 2xx and error body reads as null instead of corrupting state', async () => {
    const okAbortClient = new AdminApiClient(vi.fn(), async () => makeMockResponse({
      ok: true,
      status: 200,
      json: () => Promise.reject(new DOMException('The operation was aborted.', 'AbortError')),
    }))
    expect(await okAbortClient.listDonations({})).toBeNull()

    const errAbortClient = new AdminApiClient(vi.fn(), async () => makeMockResponse({
      ok: false,
      status: 500,
      json: () => Promise.reject(new DOMException('The operation was aborted.', 'AbortError')),
    }))
    expect(await errAbortClient.listDonations({})).toBeNull()
  })

  it('leaves a timed-out logout unconfirmed and allows a fresh attempt', async () => {
    const expired = vi.fn()
    const deadline = new AbortController()
    const timeout = vi.spyOn(AbortSignal, 'timeout').mockReturnValueOnce(deadline.signal)
    const client = new AdminApiClient(expired, async (_path, { signal }) => makeMockResponse({
      ok: true,
      status: 200,
      json: async () => {
        signal?.throwIfAborted()
        return { ok: true }
      },
    }))

    const pending = client.logout()
    deadline.abort(new DOMException('Timed out', 'TimeoutError'))
    expect(await pending).toEqual({ ok: false, status: 0, error: 'network_error', retryAfterSeconds: null })
    expect(timeout).toHaveBeenCalledWith(15_000)
    expect(expired).not.toHaveBeenCalled()
    expect((await client.logout()).ok).toBe(true)
  })

  it('preserves graceful degradation for non-JSON error pages and 401 session expiry', async () => {
    const expired = vi.fn()

    const badGatewayClient = new AdminApiClient(expired, async () => makeMockResponse({
      ok: false,
      status: 502,
      json: () => Promise.reject(new SyntaxError('Unexpected token < in JSON')),
    }))
    expect(await badGatewayClient.listDonations({})).toEqual({
      ok: false,
      status: 502,
      error: '502',
      retryAfterSeconds: null,
    })

    const rateLimitedClient = new AdminApiClient(expired, async () => makeMockResponse({
      ok: false,
      status: 429,
      headers: { 'Retry-After': '12.2' },
      json: async () => ({ error: 'rate_limited' }),
    }))
    expect(await rateLimitedClient.login('secret')).toEqual({
      ok: false,
      status: 429,
      error: 'rate_limited',
      retryAfterSeconds: 13,
    })

    const observedHeaders: Array<Readonly<Record<string, string>>> = []
    const unauthorizedClient = new AdminApiClient(expired, async (_path, init) => {
      observedHeaders.push(init.headers)
      return makeMockResponse({
        ok: false,
        status: 401,
        json: () => Promise.reject(new SyntaxError('empty body')),
      })
    })
    unauthorizedClient.setCsrf('csrf-before-expiry')
    expect(await unauthorizedClient.moderate('don_1', { action: 'approve' })).toBeNull()
    expect(expired).toHaveBeenCalledTimes(1)

    // Subsequent mutations must not reuse the cleared CSRF token.
    await unauthorizedClient.logout()
    expect(observedHeaders[0]?.['X-CSRF-Token']).toBe('csrf-before-expiry')
    expect(observedHeaders[1]?.['X-CSRF-Token']).toBeUndefined()
  })

  it('validates response shapes across all admin endpoints and rejects malformed 2xx payloads', async () => {
    const validConfig = defaultDonationConfig()
    const validCounts = { ...emptyVisibilityCounts(), total: 1, published: 1 }
    const validRecord = makeSampleRecord({
      visibility: {
        kind: 'hidden',
        moderatedAt: 1_700_000_010,
        reason: 'moderated',
        previous: { kind: 'pending_review', reason: 'url_detected' },
      },
    })

    const validResponses = new Map<string, unknown>([
      ['GET /v1/admin/session', {
        authenticated: true,
        csrfToken: 'csrf-1',
        expiresInSeconds: ADMIN_SESSION_TTL_SECONDS,
        config: validConfig,
        afdianSyncConfigured: true,
      }],
      ['POST /v1/admin/login', {
        authenticated: true,
        csrfToken: 'csrf-2',
        expiresInSeconds: ADMIN_SESSION_TTL_SECONDS,
        afdianSyncConfigured: false,
      }],
      ['POST /v1/admin/logout', { ok: true }],
      ['GET /v1/admin/donations', {
        items: [validRecord],
        nextCursor: null,
        config: validConfig,
        counts: validCounts,
      }],
      ['POST /v1/admin/donations/don_1/visibility', { record: validRecord, counts: validCounts }],
      ['POST /v1/admin/donations/sync-afdian', {
        fetched: 3,
        paid: 2,
        committed: 1,
        deduplicated: 1,
        deferred: 0,
      }],
      ['PATCH /v1/admin/donations/config', { config: validConfig }],
    ])

    const validClient = new AdminApiClient(vi.fn(), async (path, init) => makeMockResponse({
      ok: true,
      status: 200,
      json: async () => validResponses.get(`${init.method} ${path}`),
    }))

    expect((await validClient.checkSession()).ok).toBe(true)
    expect((await validClient.login('pw')).ok).toBe(true)
    expect((await validClient.logout()).ok).toBe(true)
    expect((await validClient.listDonations({}))?.ok).toBe(true)
    expect((await validClient.moderate('don_1', { action: 'restore' }))?.ok).toBe(true)
    expect((await validClient.syncAfdian())?.ok).toBe(true)
    expect((await validClient.patchConfig({ requireManualReview: true }))?.ok).toBe(true)

    const malformedClient = new AdminApiClient(vi.fn(), async () => makeMockResponse({
      ok: true,
      status: 200,
      json: async () => ({}),
    }))

    const negativeTtlClient = new AdminApiClient(vi.fn(), async () => makeMockResponse({
      ok: true,
      status: 200,
      json: async () => ({
        authenticated: true,
        csrfToken: 'csrf-3',
        expiresInSeconds: -1,
        afdianSyncConfigured: false,
      }),
    }))
    expect(await negativeTtlClient.login('pw')).toEqual({
      ok: false,
      status: 200,
      error: 'invalid_response',
      retryAfterSeconds: null,
    })

    for (const result of [
      await malformedClient.checkSession(),
      await malformedClient.login('pw'),
      await malformedClient.logout(),
      await malformedClient.listDonations({}),
      await malformedClient.moderate('don_1', { action: 'approve' }),
      await malformedClient.syncAfdian(),
      await malformedClient.patchConfig({ requireManualReview: true }),
    ]) {
      expect(result).toEqual({
        ok: false,
        status: 200,
        error: 'invalid_response',
        retryAfterSeconds: null,
      })
    }
  })

  it('formats mapped API errors with localized copy in both locales', () => {
    const cases = [
      { status: 201, error: 'invalid_response', key: 'invalidResponse' },
      { status: 403, error: 'invalid_csrf_token', key: 'invalidCsrfToken' },
      { status: 404, error: 'not_found', key: 'notFound' },
    ] as const
    for (const entry of cases) {
      const failure = {
        ok: false as const,
        status: entry.status,
        error: entry.error,
        retryAfterSeconds: null,
      }
      expect(formatApiError(failure, getCopy('en'))).toBe(getCopy('en').errors[entry.key])
      expect(formatApiError(failure, getCopy('zh-CN'))).toBe(getCopy('zh-CN').errors[entry.key])
    }
  })
})

const SAMPLE_BATCH_ID = '00000000-0000-4000-8000-000000000001'
const SAMPLE_CODE_ID = '00000000-0000-4000-8000-000000000002'
const MISSING_BATCH_ID = '00000000-0000-4000-8000-000000000099'
const ALL_ALPHABET_CODES = [
  'WS-0123-4567-89AB-CDEF',
  'WS-GHJK-MNPQ-RSTV-WXYZ',
] as const

function makeSampleBatchInput(overrides: Partial<BatchInput> = {}): BatchInput {
  return {
    plan: 'month',
    count: 2,
    max_uses: 3,
    expires_at: null,
    note: 'Launch batch',
    ...overrides,
  }
}

function makeSampleBatch(overrides: Partial<CodeBatch> = {}): CodeBatch {
  return {
    id: SAMPLE_BATCH_ID,
    plan: 'long_term',
    code_count: 2,
    max_uses: 3,
    total_used_count: 1,
    expires_at: null,
    revoked: false,
    note: 'Launch batch',
    created_at: 1_800_000_000,
    ...overrides,
  }
}

function makeSamplePreview(overrides: Partial<CodePreview> = {}): CodePreview {
  return {
    id: SAMPLE_CODE_ID,
    seq: 1,
    preview: 'WS-••••-WXYZ',
    used_count: 0,
    revoked: false,
    last_redeemed_at: null,
    ...overrides,
  }
}

function createSuperShareWorkerHarness(now: number) {
  const { store: wallStore, db: wallDb } = createInMemoryWallStoreWithDb()
  const { store: supershareStore, db: supershareDb } = createInMemorySuperShareStoreWithDb()
  const adminPassword = randomBytes(16).toString('hex')
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(wallStore),
    SUPERSHARE_CODES: createSuperShareNamespaceFromStore(supershareStore),
    AFDIAN_USER_ID: 'creator',
    ALLOWED_ORIGINS: 'https://windshare.cc',
    DONATE_API_ORIGIN: API_ORIGIN,
    DONATE_ADMIN_PASSWORD: adminPassword,
  }

  let cookie = ''
  const requests: Array<{
    readonly path: string
    readonly method: string
    readonly csrf: string | null
    readonly signal: AbortSignal | undefined
  }> = []

  const workerFetch: AdminFetchFn = async (path, init) => {
    const headers = new Headers(init.headers)
    headers.set('Origin', API_ORIGIN)
    if (cookie.length > 0) headers.set('Cookie', cookie)
    requests.push({
      path,
      method: init.method,
      csrf: headers.get('X-CSRF-Token'),
      signal: init.signal,
    })

    const res = await handleWorkerFetch(
      new Request(`${API_ORIGIN}${path}`, {
        method: init.method,
        headers,
        ...(init.body === undefined ? {} : { body: init.body }),
      }),
      env,
      { nowSec: () => now },
    )
    const setCookie = res.headers.get('set-cookie')
    if (setCookie !== null) {
      cookie = setCookie.split(';', 1)[0] ?? ''
    }
    return res
  }

  return {
    adminPassword,
    supershareStore,
    requests,
    workerFetch,
    close: () => {
      wallDb.close()
      supershareDb.close()
    },
  }
}

describe('AdminApiClient.codes SuperShare contract and wiring', () => {
  it('round-trips generate, cursor-paginated list endpoints, and revoke against the real worker', async () => {
    const now = 1_800_000_000
    const harness = createSuperShareWorkerHarness(now)
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const client = new AdminApiClient(vi.fn(), harness.workerFetch)
      const login = await client.login(harness.adminPassword)
      expect(login.ok).toBe(true)
      if (!login.ok) throw new Error('expected login to succeed')
      client.setCsrf(login.data.csrfToken)

      // Seed 25 extra batches at the same timestamp so batch pagination exercises colon cursor encoding.
      for (let i = 0; i < 25; i += 1) {
        harness.supershareStore.createCodes(makeSampleBatchInput({ count: 1, note: null }), now)
      }

      const signal = new AbortController().signal
      const created = await client.codes.generate(
        makeSampleBatchInput({ count: 26, expires_at: now + 3600 }),
        signal,
      )
      expect(created?.ok).toBe(true)
      if (!created?.ok) throw new Error('expected code generation to succeed')
      expect(created.status).toBe(201)
      expect(created.data.batch.code_count).toBe(26)
      expect(created.data.batch.note).toBe('Launch batch')
      expect(created.data.codes).toHaveLength(26)

      const firstBatches = await client.codes.batches(null, signal)
      expect(firstBatches?.ok).toBe(true)
      if (!firstBatches?.ok) throw new Error('expected first batch page to succeed')
      expect(firstBatches.data.items).toHaveLength(25)
      expect(firstBatches.data.nextCursor).toContain(':')

      const secondBatches = await client.codes.batches(firstBatches.data.nextCursor, signal)
      expect(secondBatches?.ok).toBe(true)
      if (!secondBatches?.ok) throw new Error('expected second batch page to succeed')
      expect(secondBatches.data.items).toHaveLength(1)
      expect(secondBatches.data.nextCursor).toBeNull()
      const pagedBatchIds = new Set(
        [...firstBatches.data.items, ...secondBatches.data.items].map(item => item.id),
      )
      expect(pagedBatchIds.size).toBe(26)
      expect(pagedBatchIds.has(created.data.batch.id)).toBe(true)

      const batchId = created.data.batch.id
      const firstCodes = await client.codes.codes(batchId, null, signal)
      expect(firstCodes?.ok).toBe(true)
      if (!firstCodes?.ok) throw new Error('expected first code page to succeed')
      expect(firstCodes.data.items).toHaveLength(25)
      expect(firstCodes.data.nextCursor).toBe('25')

      const secondCodes = await client.codes.codes(batchId, firstCodes.data.nextCursor, signal)
      expect(secondCodes?.ok).toBe(true)
      if (!secondCodes?.ok) throw new Error('expected second code page to succeed')
      expect(secondCodes.data.items).toHaveLength(1)
      expect(secondCodes.data.items[0]?.seq).toBe(26)
      expect(secondCodes.data.nextCursor).toBeNull()

      const firstCodeId = firstCodes.data.items[0]!.id
      expect(await client.codes.revoke({ code_id: firstCodeId }, signal)).toEqual({
        ok: true,
        status: 200,
        data: { ok: true },
      })
      expect(await client.codes.revoke({ batch_id: batchId }, signal)).toEqual({
        ok: true,
        status: 200,
        data: { ok: true },
      })
      expect(await client.codes.revoke({ batch_id: MISSING_BATCH_ID }, signal)).toEqual({
        ok: false,
        status: 404,
        error: 'not_found',
        retryAfterSeconds: null,
      })

      // Skip index 0 (POST /v1/admin/login); check CSRF, cursor encoding, and signal on every codes call.
      const codeRequests = harness.requests.slice(1)
      expect(codeRequests.every(req => req.signal === signal)).toBe(true)
      expect(codeRequests[0]).toMatchObject({
        path: '/v1/admin/supershare/codes',
        method: 'POST',
        csrf: login.data.csrfToken,
      })
      expect(codeRequests[1]).toMatchObject({
        path: '/v1/admin/supershare/batches',
        method: 'GET',
        csrf: null,
      })
      expect(codeRequests[2]?.path).toBe(
        `/v1/admin/supershare/batches?after=${encodeURIComponent(firstBatches.data.nextCursor!)}`,
      )
      expect(codeRequests[2]?.path).toContain('%3A')
      expect(codeRequests[3]?.path).toBe(`/v1/admin/supershare/batches/${batchId}/codes`)
      expect(codeRequests[4]?.path).toBe(`/v1/admin/supershare/batches/${batchId}/codes?after=25`)
      expect(codeRequests[5]).toMatchObject({
        path: '/v1/admin/supershare/revoke',
        method: 'POST',
        csrf: login.data.csrfToken,
      })
    } finally {
      logSpy.mockRestore()
      harness.close()
    }
  })

  it('validates SuperShare response schemas, rejects malformed 2xx payloads, and percent-encodes batch IDs', async () => {
    const signal = new AbortController().signal
    const validBatch = makeSampleBatch()
    const validPreview = makeSamplePreview({ last_redeemed_at: 1_800_000_123 })
    const observedPaths: string[] = []

    const validResponses = new Map<string, { readonly status: number; readonly body: unknown }>([
      ['GET /v1/admin/supershare/batches', { status: 200, body: { items: [validBatch], nextCursor: null } }],
      [
        'GET /v1/admin/supershare/batches/batch%2Fwith%3Freserved/codes',
        { status: 200, body: { items: [validPreview], nextCursor: '1' } },
      ],
      ['POST /v1/admin/supershare/codes', { status: 201, body: { batch: validBatch, codes: [...ALL_ALPHABET_CODES] } }],
      ['POST /v1/admin/supershare/revoke', { status: 200, body: { ok: true } }],
    ])

    const validClient = new AdminApiClient(vi.fn(), async (path, init) => {
      observedPaths.push(path)
      const entry = validResponses.get(`${init.method} ${path}`)
      return makeMockResponse({
        ok: true,
        status: entry?.status ?? 200,
        json: async () => entry?.body,
      })
    })

    expect((await validClient.codes.batches(null, signal))?.ok).toBe(true)
    expect((await validClient.codes.codes('batch/with?reserved', null, signal))?.ok).toBe(true)
    expect((await validClient.codes.generate(makeSampleBatchInput(), signal))?.ok).toBe(true)
    expect((await validClient.codes.revoke({ batch_id: SAMPLE_BATCH_ID }, signal))?.ok).toBe(true)
    expect(observedPaths[1]).toBe('/v1/admin/supershare/batches/batch%2Fwith%3Freserved/codes')

    const makePayloadClient = (body: unknown, status = 200) =>
      new AdminApiClient(vi.fn(), async () => makeMockResponse({ ok: true, status, json: async () => body }))

    const invalidBatchPayloads: readonly unknown[] = [
      {},
      { items: 'not-an-array', nextCursor: null },
      { items: [validBatch], nextCursor: 123 },
      { items: [{ ...validBatch, plan: 'year' }], nextCursor: null },
      { items: [{ ...validBatch, total_used_count: -1 }], nextCursor: null },
      { items: [{ ...validBatch, code_count: 1.5 }], nextCursor: null },
      { items: [{ ...validBatch, expires_at: '2026-01-01' }], nextCursor: null },
      { items: [{ ...validBatch, note: 42 }], nextCursor: null },
      { items: [{ ...validBatch, revoked: 1 }], nextCursor: null },
    ]
    for (const payload of invalidBatchPayloads) {
      expect(await makePayloadClient(payload).codes.batches(null, signal)).toEqual({
        ok: false,
        status: 200,
        error: 'invalid_response',
        retryAfterSeconds: null,
      })
    }

    const invalidPreviewPayloads: readonly unknown[] = [
      {},
      { items: [{ ...validPreview, seq: -1 }], nextCursor: null },
      { items: [{ ...validPreview, used_count: 0.5 }], nextCursor: null },
      { items: [{ ...validPreview, last_redeemed_at: 'now' }], nextCursor: null },
      { items: [{ ...validPreview, preview: null }], nextCursor: null },
    ]
    for (const payload of invalidPreviewPayloads) {
      expect(await makePayloadClient(payload).codes.codes(SAMPLE_BATCH_ID, null, signal)).toEqual({
        ok: false,
        status: 200,
        error: 'invalid_response',
        retryAfterSeconds: null,
      })
    }

    const invalidCreatedPayloads: readonly unknown[] = [
      {},
      { batch: { ...validBatch, plan: 'year' }, codes: [...ALL_ALPHABET_CODES] },
      { batch: validBatch, codes: [ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['WS-0123-4567-89AB-CDE', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['WS-0000-0000-0000-000I', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['WS-0000-0000-0000-000L', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['WS-0000-0000-0000-000O', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['WS-0000-0000-0000-000U', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['ws-0123-4567-89ab-cdef', ALL_ALPHABET_CODES[0]] },
      { batch: validBatch, codes: ['XX-0123-4567-89AB-CDEF', ALL_ALPHABET_CODES[0]] },
    ]
    for (const payload of invalidCreatedPayloads) {
      expect(await makePayloadClient(payload, 201).codes.generate(makeSampleBatchInput(), signal)).toEqual({
        ok: false,
        status: 201,
        error: 'invalid_response',
        retryAfterSeconds: null,
      })
    }

    const truncatedGenerateClient = new AdminApiClient(vi.fn(), async () => makeMockResponse({
      ok: true,
      status: 201,
      json: () => Promise.reject(new SyntaxError('Unexpected end of JSON input')),
    }))
    expect(await truncatedGenerateClient.codes.generate(makeSampleBatchInput(), signal)).toEqual({
      ok: false,
      status: 201,
      error: 'invalid_response',
      retryAfterSeconds: null,
    })

    for (const payload of [{}, { ok: false }]) {
      expect(await makePayloadClient(payload).codes.revoke({ batch_id: SAMPLE_BATCH_ID }, signal)).toEqual({
        ok: false,
        status: 200,
        error: 'invalid_response',
        retryAfterSeconds: null,
      })
    }
  })

  it('wires 401 session expiry, CSRF clearing, and AbortSignal cancellation across client.codes.*', async () => {
    const expired = vi.fn()
    const observedHeaders: Array<Readonly<Record<string, string>>> = []
    const unauthorizedClient = new AdminApiClient(expired, async (_path, init) => {
      observedHeaders.push(init.headers)
      return makeMockResponse({
        ok: false,
        status: 401,
        json: async () => ({ error: 'unauthorized' }),
      })
    })

    const signal = new AbortController().signal
    unauthorizedClient.setCsrf('csrf-before-codes-401')
    expect(await unauthorizedClient.codes.batches(null, signal)).toBeNull()
    expect(expired).toHaveBeenCalledTimes(1)

    // After 401 clears CSRF, subsequent mutations must not resend the stale token and still trigger expiry.
    expect(await unauthorizedClient.codes.revoke({ batch_id: SAMPLE_BATCH_ID }, signal)).toBeNull()
    expect(observedHeaders[1]?.['X-CSRF-Token']).toBeUndefined()
    expect(expired).toHaveBeenCalledTimes(2)

    unauthorizedClient.setCsrf('csrf-before-generate-401')
    expect(await unauthorizedClient.codes.generate(makeSampleBatchInput(), signal)).toBeNull()
    expect(observedHeaders[2]?.['X-CSRF-Token']).toBe('csrf-before-generate-401')
    expect(expired).toHaveBeenCalledTimes(3)

    const abortExpired = vi.fn()
    const observedSignals: Array<AbortSignal | undefined> = []
    const abortingClient = new AdminApiClient(abortExpired, async (_path, init) => {
      observedSignals.push(init.signal)
      throw new DOMException('The operation was aborted.', 'AbortError')
    })

    const controller = new AbortController()
    controller.abort()
    expect(await abortingClient.codes.batches(null, controller.signal)).toBeNull()
    expect(await abortingClient.codes.codes(SAMPLE_BATCH_ID, null, controller.signal)).toBeNull()
    expect(await abortingClient.codes.generate(makeSampleBatchInput(), controller.signal)).toBeNull()
    expect(await abortingClient.codes.revoke({ code_id: SAMPLE_CODE_ID }, controller.signal)).toBeNull()
    expect(observedSignals).toEqual([
      controller.signal,
      controller.signal,
      controller.signal,
      controller.signal,
    ])

    const midBodyAbortClient = new AdminApiClient(abortExpired, async () => makeMockResponse({
      ok: true,
      status: 201,
      json: () => Promise.reject(new DOMException('The operation was aborted.', 'AbortError')),
    }))
    expect(await midBodyAbortClient.codes.generate(makeSampleBatchInput(), controller.signal)).toBeNull()
    expect(abortExpired).not.toHaveBeenCalled()
  })
})
