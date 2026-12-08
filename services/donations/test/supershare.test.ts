import { createHash, randomBytes } from 'node:crypto'
import { describe, expect, it, vi } from 'vitest'
import type { DonationsEnv } from '../src/env'
import { MAX_CODES, MAX_NOTE_LENGTH, MAX_USES, type CodeBatch, type CodePage, type CodePreview, type CreatedCodes } from '../src/model'
import { handleWorkerFetch } from '../src/router'
import { requestSource } from '../src/source'
import { canonicalCode, displayCode, generateCode, hashCode } from '../src/supershare/code'
import {
  createInMemorySuperShareStoreWithDb,
  createInMemoryWallStoreWithDb,
  createSuperShareNamespaceFromStore,
  createWallNamespaceFromStore,
} from './wall-harness'

const now = 1_800_000_000
const origin = 'https://donate.windshare.cc'
const publicOrigin = 'https://donate.ourworld.top'
const proxy = '2001:db8:1::1'
const input = { plan: 'month' as const, count: 1, max_uses: 2, expires_at: null, note: null }

function environment(overrides: Partial<DonationsEnv> = {}) {
  const { store: wallStore, db: wallDb } = createInMemoryWallStoreWithDb()
  const { store: supershare, db: supershareDb } = createInMemorySuperShareStoreWithDb()
  const wallCalls = vi.fn()
  const codeCalls = vi.fn()
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(wallStore, { onCall: wallCalls }),
    SUPERSHARE_CODES: createSuperShareNamespaceFromStore(supershare, { onCall: codeCalls }),
    AFDIAN_USER_ID: '',
    ALLOWED_ORIGINS: publicOrigin,
    DONATE_API_ORIGIN: origin,
    DONATE_PUBLIC_ORIGIN: publicOrigin,
    TRUSTED_PROXY_IPS: proxy,
    DONATE_ADMIN_PASSWORD: randomBytes(24).toString('hex'),
    KOFI_VERIFICATION_TOKEN: 'kofi-test-token',
    NOWPAYMENTS_API_KEY: 'test',
    NOWPAYMENTS_IPN_SECRET: 'test',
    ...overrides,
  }
  function post(path: string, data: unknown, headers: Record<string, string> = {}) {
    return handleWorkerFetch(
      new Request(origin + '/v1/' + path, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Origin: publicOrigin, ...headers },
        body: JSON.stringify(data),
      }),
      env,
      { nowSec: () => now },
    )
  }
  function close() {
    wallDb.close()
    supershareDb.close()
  }
  return { wallDb, wallStore, db: supershareDb, supershare, env, wallCalls, codeCalls, post, close }
}

describe('SuperShare code and transaction semantics', () => {
  it('encodes every bit and canonicalizes aliases without trimming a bare WS prefix', () => {
    expect(generateCode(Buffer.alloc(10))).toBe('0000000000000000')
    expect(generateCode(Buffer.alloc(10, 255))).toBe('ZZZZZZZZZZZZZZZZ')
    const raw = 'WS011ABCDEFGHIJK'.replace('I', '1')
    expect(canonicalCode(' ws- WSoi-labc-defg-hijk ')).toBe(raw)
    expect(canonicalCode(raw)).toBe(raw)
    expect(canonicalCode(displayCode(raw))).toBe(raw)
    expect(canonicalCode('U'.repeat(16))).toBeNull()
    expect(hashCode(raw)).toBe(
      createHash('sha256')
        .update('windshare/supershare-code/v1\0' + raw)
        .digest('hex'),
    )
  })

  it('replays across IP changes and expiry for 24 hours, and evicts stale rows and buckets', () => {
    const { db, store: s } = createInMemorySuperShareStoreWithDb()
    const { codes } = s.createCodes({ ...input, expires_at: now + 86401 }, now)
    const codeHash = hashCode(canonicalCode(codes[0])!)
    const key = 'a'.repeat(32)
    const attempt = { now, codeHash, source: 'a', idempotencyKey: key }
    const success = { status: 'redeemed', plan: 'month' }
    expect(s.redeemCode(attempt)).toEqual(success)
    expect(s.redeemCode({ ...attempt, now: now + 86399, source: 'b' })).toEqual(success)
    expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(1)
    // After 24h, the same key consumes the second use and opens a fresh replay window across expiry.
    expect(s.redeemCode({ ...attempt, now: now + 86400 })).toEqual(success)
    expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(2)
    expect(s.redeemCode({ ...attempt, now: now + 86402, source: 'b' })).toEqual(success)
    // Once the second replay window also expires, the expired code rejects and stale rows/buckets evict.
    expect(s.redeemCode({ ...attempt, now: now + 172800, source: 'b' }).status).toBe(
      'invalid',
    )
    expect(db.prepare('SELECT * FROM supershare_redemptions').all()).toHaveLength(0)
    expect(
      db.prepare('SELECT bucket_key FROM rate_limits WHERE updated_at <= ?').all(now + 172800 - 3600),
    ).toHaveLength(0)
    db.close()
  })

  it('stops idempotent replay immediately upon code or batch revocation and purges cached rows', () => {
    const { db, store: s } = createInMemorySuperShareStoreWithDb()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const { batch, codes } = s.createCodes({ ...input, count: 2 }, now)
      const page = s.listBatchCodes(batch.id, null)!
      const [first, second] = page.items
      const firstHash = hashCode(canonicalCode(codes[0])!)
      const secondHash = hashCode(canonicalCode(codes[1])!)
      const keyA = 'a'.repeat(32)
      const keyB = 'b'.repeat(32)
      expect(s.redeemCode({ now, codeHash: firstHash, source: 'a', idempotencyKey: keyA })).toEqual({
        status: 'redeemed',
        plan: 'month',
      })
      expect(s.redeemCode({ now, codeHash: secondHash, source: 'a', idempotencyKey: keyB })).toEqual({
        status: 'redeemed',
        plan: 'month',
      })
      expect(db.prepare('SELECT * FROM supershare_redemptions').all()).toHaveLength(2)

      // Revoking one code purges only its replay row and immediately rejects retries with code_revoked.
      expect(s.revokeCodes({ code_id: first!.id })).toBe('revoked')
      expect(db.prepare('SELECT code_id FROM supershare_redemptions').all()).toEqual([{ code_id: second!.id }])
      expect(
        s.redeemCode({ now: now + 1, codeHash: firstHash, source: 'a', idempotencyKey: keyA }),
      ).toEqual({ status: 'invalid' })
      expect(
        s.redeemCode({ now: now + 1, codeHash: secondHash, source: 'b', idempotencyKey: keyB }),
      ).toEqual({ status: 'redeemed', plan: 'month' })

      // Revoking the batch purges remaining replay rows and immediately rejects retries with batch_revoked.
      expect(s.revokeCodes({ batch_id: batch.id })).toBe('revoked')
      expect(db.prepare('SELECT * FROM supershare_redemptions').all()).toHaveLength(0)
      expect(
        s.redeemCode({ now: now + 2, codeHash: secondHash, source: 'b', idempotencyKey: keyB }),
      ).toEqual({ status: 'invalid' })

      const reasons = warn.mock.calls.map(([line]) => (JSON.parse(String(line)) as { reason?: string }).reason)
      expect(reasons).toEqual(['code_revoked', 'batch_revoked'])
    } finally {
      warn.mockRestore()
      db.close()
    }
  })

  it('orders pages by export sequence and stores only a hash and four-character suffix', () => {
    const { store: s, db } = createInMemorySuperShareStoreWithDb()
    const { codes, batch } = s.createCodes({ ...input, count: 100, expires_at: now + 1 }, now)
    let after: number | null = null
    let expected = 0
    do {
      const page: CodePage<CodePreview> = s.listBatchCodes(batch.id, after)!
      for (const item of page.items) {
        expect(item.seq).toBe(++expected)
        const full = codes[item.seq - 1]!
        expect(item.preview).toBe('WS-••••-' + full.slice(-4))
        expect(item).not.toHaveProperty('code_hash')
        const stored = JSON.stringify(db.prepare('SELECT * FROM supershare_codes WHERE id=?').get(item.id))
        expect(stored).not.toContain(full)
        expect(stored).not.toContain(canonicalCode(full))
      }
      expect(page.nextCursor).toBe(expected === 100 ? null : String(expected))
      after = page.nextCursor === null ? null : Number(page.nextCursor)
    } while (after !== null)
    expect(
      s.redeemCode({
        codeHash: hashCode(canonicalCode(codes[0])!),
        idempotencyKey: null,
        source: 'test',
        now: now + 1,
      }).status,
    ).toBe('invalid')
    db.close()
  })

  it('pages tied timestamps without repeating batches and omits secrets from audit logs', () => {
    const { store: s, db } = createInMemorySuperShareStoreWithDb()
    const log = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const batches = Array.from({ length: 27 }, () => s.createCodes(input, now))
      const first = s.listCodeBatches(null)
      const last = first.items.at(-1)!
      expect(first.nextCursor).toBe(now + ':' + last.id)
      const second = s.listCodeBatches(last)
      expect(second.nextCursor).toBeNull()
      const ids = first.items.concat(second.items).map(b => b.id)
      expect(ids).toEqual(
        batches
          .map(item => item.batch.id)
          .sort()
          .reverse(),
      )
      const code = batches[0]!.codes[0]!
      s.redeemCode({
        codeHash: hashCode(canonicalCode(code)!),
        source: proxy,
        now,
        idempotencyKey: 'private-key',
      })
      const events = JSON.stringify(log.mock.calls)
      for (const secret of [code, canonicalCode(code), proxy, 'private-key'])
        expect(events).not.toContain(secret)
    } finally {
      log.mockRestore()
      db.close()
    }
  })

  it('rejects malformed requests and non-hex replay keys at the edge without leaking them', async () => {
    const { supershare, db, wallCalls, codeCalls, post, close } = environment()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const code = generateCode()
      for (const data of [{ code: 'bad' }, { code, extra: true }, { code: [] }]) {
        expect(await (await post('supershare/redeem', data)).json()).toEqual({ error: 'supershare_code_invalid' })
      }
      for (const badKey of ['', '   ', '1', 'a', 'a,b', '0'.repeat(31), '0'.repeat(33), 'g'.repeat(32)]) {
        const invalidRes = await post('supershare/redeem', { code }, { 'Idempotency-Key': badKey })
        expect(invalidRes.status).toBe(400)
        expect(await invalidRes.json()).toEqual({ error: 'invalid_idempotency_key' })
      }
      expect((await post('supershare/redeem', { code: 'a'.repeat(1025) })).status).toBe(413)
      expect(wallCalls).not.toHaveBeenCalled()
      expect(codeCalls).not.toHaveBeenCalled()
      const warnLog = JSON.stringify(warn.mock.calls)
      const warnPayloads = warn.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>)
      const warnReasons = warnPayloads.map(entry => entry.reason)
      expect(warnReasons).toContain('invalid_idempotency_key')
      expect(warnPayloads.every(entry => !('source_bucket' in entry))).toBe(true)
      expect(warnLog).not.toContain('g'.repeat(32))

      // Omitted Idempotency-Key stays allowed (no replay stored); 32-hex keys normalize to lowercase.
      const { codes } = supershare.createCodes({ ...input, count: 2, max_uses: 1 }, now)
      const omitted = await post('supershare/redeem', { code: codes[0]! })
      expect(omitted.status).toBe(200)
      expect(db.prepare('SELECT * FROM supershare_redemptions').all()).toHaveLength(0)

      const upperKey = '0123456789ABCDEF0123456789ABCDEF'
      const firstHex = await post('supershare/redeem', { code: codes[1]! }, { 'Idempotency-Key': ` ${upperKey} ` })
      expect(firstHex.status).toBe(200)
      const replayHex = await post('supershare/redeem', { code: codes[1]! }, { 'Idempotency-Key': upperKey.toLowerCase() })
      expect(replayHex.status).toBe(200)
      expect(supershare.listCodeBatches(null).items[0]?.total_used_count).toBe(2)
      expect(wallCalls).not.toHaveBeenCalled()

      const errorLog = vi.spyOn(console, 'error').mockImplementation(() => {})
      try {
        const storageErr = Object.assign(new Error('do_overloaded'), {
          retryable: true,
          overloaded: true,
        })
        vi.spyOn(supershare, 'redeemCode').mockImplementation(() => {
          throw storageErr
        })
        const res = await post('supershare/redeem', { code })
        expect(res.status).toBe(503)
        expect(res.headers.get('Cache-Control')).toBe('no-store')
        expect(await res.json()).toEqual({ error: 'service_unavailable' })

        const parsedErrors = errorLog.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>)
        expect(parsedErrors).toContainEqual(
          expect.objectContaining({
            event: 'supershare_storage_unavailable',
            message: 'do_overloaded',
            retryable: true,
            overloaded: true,
          }),
        )
        expect(parsedErrors.every(entry => !('source_bucket' in entry))).toBe(true)
        expect(JSON.stringify(errorLog.mock.calls)).not.toContain(code)
      } finally {
        errorLog.mockRestore()
      }
    } finally {
      warn.mockRestore()
      close()
    }
  })

  it('keeps 429 redeem rejections read-only even when stale buckets and replay rows exist', () => {
    const executedSql: string[] = []
    const { store: s, db } = createInMemorySuperShareStoreWithDb({
      onSqlExec: (query) => {
        executedSql.push(query.trimStart().toUpperCase())
      },
    })
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const { batch } = s.createCodes({ ...input, max_uses: 1 }, now)
      const codeId = s.listBatchCodes(batch.id, null)!.items[0]!.id
      const hotSource = '198.51.100.7'
      const randomHash = hashCode(generateCode())

      for (let i = 0; i < 12; i += 1) {
        expect(s.redeemCode({ now, codeHash: randomHash, source: hotSource, idempotencyKey: null }).status).toBe('invalid')
      }
      // Seed stale rows right before the 429 call so any premature cleanup would mutate SQLite.
      db.prepare('INSERT INTO rate_limits (bucket_key, tokens, updated_at) VALUES (?, ?, ?)').run(
        'supershare:ip:stale-429-check',
        11,
        now - 3601,
      )
      db.prepare(
        'INSERT INTO supershare_redemptions (code_id, idempotency_key, plan, created_at) VALUES (?, ?, ?, ?)',
      ).run(codeId, 'a'.repeat(32), 'month', now - 86401)

      executedSql.length = 0
      const limited = s.redeemCode({ now, codeHash: randomHash, source: hotSource, idempotencyKey: null })
      expect(limited).toEqual({ status: 'rate_limited', retryAfterSeconds: 5 })
      expect(executedSql.length).toBeGreaterThan(0)
      expect(executedSql.every(q => q.startsWith('SELECT'))).toBe(true)
      expect(
        db.prepare("SELECT bucket_key FROM rate_limits WHERE bucket_key = 'supershare:ip:stale-429-check'").all(),
      ).toHaveLength(1)
      expect(db.prepare('SELECT code_id FROM supershare_redemptions').all()).toHaveLength(1)

      // Next admitted request from an independent IP performs both deferred cleanups.
      expect(s.redeemCode({ now, codeHash: randomHash, source: '198.51.100.8', idempotencyKey: null }).status).toBe('invalid')
      expect(
        db.prepare("SELECT bucket_key FROM rate_limits WHERE bucket_key = 'supershare:ip:stale-429-check'").all(),
      ).toHaveLength(0)
      expect(db.prepare('SELECT code_id FROM supershare_redemptions').all()).toHaveLength(0)
    } finally {
      warn.mockRestore()
      db.close()
    }
  })

  it('isolates SuperShareCodes schema and DO overload from DonationWall webhooks, wall reads, and admin auth', async () => {
    const ctx = environment()
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const wallTables = ctx.wallDb.prepare("SELECT name FROM sqlite_master WHERE type = 'table'").all() as Array<{ name: string }>
      const codeTables = ctx.db.prepare("SELECT name FROM sqlite_master WHERE type = 'table'").all() as Array<{ name: string }>
      expect(wallTables.some(t => t.name.startsWith('supershare_'))).toBe(false)
      expect(codeTables.some(t => t.name === 'donations' || t.name === 'admin_sessions' || t.name === 'donation_config')).toBe(false)

      const overloaded = Object.assign(new Error('Durable Object overloaded'), { overloaded: true })
      vi.spyOn(ctx.supershare, 'redeemCode').mockImplementation(() => { throw overloaded })
      vi.spyOn(ctx.supershare, 'listCodeBatches').mockImplementation(() => { throw overloaded })

      const redeemRes = await ctx.post('supershare/redeem', { code: generateCode() })
      expect(redeemRes.status).toBe(503)
      expect(ctx.wallCalls).not.toHaveBeenCalled()
      expect(ctx.codeCalls).toHaveBeenCalledTimes(1)

      // Public wall, payment webhook, and admin auth/donations continue serving cleanly from DONATION_WALL.
      const wallRes = await handleWorkerFetch(new Request(`${origin}/v1/donations/wall`), ctx.env, { nowSec: () => now })
      expect(wallRes.status).toBe(200)

      const kofiRes = await handleWorkerFetch(
        new Request(`${origin}/v1/donations/webhooks/kofi`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
          body: new URLSearchParams({
            data: JSON.stringify({
              verification_token: 'kofi-test-token',
              type: 'Donation',
              kofi_transaction_id: 'KOFI-ISOLATED-1',
              amount: '10.00',
              currency: 'USD',
              is_public: true,
              from_name: 'Alice',
              message: 'Great work',
            }),
          }).toString(),
        }),
        ctx.env,
        { nowSec: () => now },
      )
      expect(kofiRes.status).toBe(200)

      const loginRes = await ctx.post('admin/login', { password: ctx.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''

      const sessionRes = await handleWorkerFetch(
        new Request(`${origin}/v1/admin/session`, { headers: { Cookie: cookie } }),
        ctx.env,
        { nowSec: () => now },
      )
      expect(sessionRes.status).toBe(200)
      expect(ctx.codeCalls).toHaveBeenCalledTimes(1)

      // Admin SuperShare routes fail closed with 503 when only SUPERSHARE_CODES is overloaded.
      const batchesRes = await handleWorkerFetch(
        new Request(`${origin}/v1/admin/supershare/batches`, { headers: { Cookie: cookie } }),
        ctx.env,
        { nowSec: () => now },
      )
      expect(batchesRes.status).toBe(503)
      expect(await batchesRes.json()).toEqual({ error: 'service_unavailable' })
      expect(ctx.codeCalls).toHaveBeenCalledTimes(2)
      expect(errorSpy).toHaveBeenCalledTimes(2)
    } finally {
      logSpy.mockRestore()
      errorSpy.mockRestore()
      ctx.close()
    }
  })

  it('sanitizes batch notes and enforces MAX_NOTE_LENGTH after normalization', async () => {
    const ctx = environment()
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const loginRes = await ctx.post('admin/login', { password: ctx.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''
      const { csrfToken } = await loginRes.json() as { csrfToken: string }
      const createBatch = (note: unknown) =>
        ctx.post('admin/supershare/codes', { ...input, note }, { Cookie: cookie, 'X-CSRF-Token': csrfToken })

      const sanitizedRes = await createBatch('  \u0000\u202Ecampaign\u200B\r\n\tbatch\u00AD  ')
      expect(sanitizedRes.status).toBe(201)
      expect(((await sanitizedRes.json()) as CreatedCodes).batch.note).toBe('campaign batch')

      const exact200 = 'a'.repeat(MAX_NOTE_LENGTH)
      const paddedRes = await createBatch(`  \u202E${exact200}\u200B\u0000  `)
      expect(paddedRes.status).toBe(201)
      expect(((await paddedRes.json()) as CreatedCodes).batch.note).toBe(exact200)

      const emoji200 = '😀'.repeat(MAX_NOTE_LENGTH)
      const emojiRes = await createBatch(` ${emoji200} `)
      expect(emojiRes.status).toBe(201)
      expect(((await emojiRes.json()) as CreatedCodes).batch.note).toBe(emoji200)

      const invisibleOnlyRes = await createBatch(' \u200B\u202E\u0000\uFEFF\n ')
      expect(invisibleOnlyRes.status).toBe(201)
      expect(((await invisibleOnlyRes.json()) as CreatedCodes).batch.note).toBeNull()

      for (const badNote of ['x'.repeat(MAX_NOTE_LENGTH + 1), '😀'.repeat(MAX_NOTE_LENGTH + 1), 123, []]) {
        const rejected = await createBatch(badNote)
        expect(rejected.status).toBe(400)
        expect(await rejected.json()).toEqual({ error: 'invalid_batch' })
      }
    } finally {
      logSpy.mockRestore()
      ctx.close()
    }
  })
})

describe('SuperShare source bucket privacy and daily rotation', () => {
  it('logs domain-separated daily-keyed source_bucket tags that rotate across UTC days without leaking raw IPs or bucket keys', () => {
    const { store: s, db } = createInMemorySuperShareStoreWithDb()
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const hotSource = '198.51.100.7'
      const randomHash = hashCode(generateCode())
      for (let i = 0; i < 12; i += 1) {
        expect(s.redeemCode({ now, codeHash: randomHash, source: hotSource, idempotencyKey: null }).status).toBe('invalid')
      }
      expect(s.redeemCode({ now, codeHash: randomHash, source: hotSource, idempotencyKey: null }).status).toBe('rate_limited')

      const unkeyedDigest = createHash('sha256')
        .update('windshare/supershare-source/v1\0')
        .update(hotSource)
        .digest('hex')
      const dayOneEvents = warn.mock.calls.map(([line]) => JSON.parse(String(line)) as { reason?: string; source_bucket?: string })
      const hotUnknownTag = dayOneEvents[0]?.source_bucket
      const hotRateLimitedTag = dayOneEvents.find(entry => entry.reason === 'rate_limited')?.source_bucket
      expect(hotUnknownTag).toMatch(/^[0-9a-f]{32}$/)
      expect(hotRateLimitedTag).toBe(hotUnknownTag)
      expect(hotUnknownTag).not.toBe(unkeyedDigest.slice(0, 32))

      const storedBucketKeys = (
        db.prepare('SELECT bucket_key FROM rate_limits').all() as Array<{ bucket_key: string }>
      ).map(row => row.bucket_key)
      expect(JSON.stringify(storedBucketKeys)).not.toContain(hotSource)
      expect(JSON.stringify(storedBucketKeys)).not.toContain(hotUnknownTag!)

      warn.mockClear()
      expect(s.redeemCode({ now: now + 86_400, codeHash: randomHash, source: hotSource, idempotencyKey: null }).status).toBe('invalid')
      const nextDayTag = (JSON.parse(String(warn.mock.calls[0]?.[0])) as { source_bucket?: string }).source_bucket
      expect(nextDayTag).toMatch(/^[0-9a-f]{32}$/)
      expect(nextDayTag).not.toBe(hotUnknownTag)
    } finally {
      warn.mockRestore()
      db.close()
    }
  })
})

describe('SuperShare replay conflict recovery', () => {
  it('updates an existing expired replay row via ON CONFLICT DO UPDATE when bounded cleanup leaves it behind', () => {
    const { db, store: s } = createInMemorySuperShareStoreWithDb()
    try {
      const { batch, codes } = s.createCodes({ ...input, max_uses: 2 }, now)
      const codeId = s.listBatchCodes(batch.id, null)!.items[0]!.id
      const codeHash = hashCode(canonicalCode(codes[0])!)
      const targetKey = 'a'.repeat(32)
      const staleBeforeTarget = now - 100_000
      const targetExpiredAt = now - 86_400

      // Seed 32 strictly older expired rows (matching CLEANUP_BATCH) plus the target expired row
      // so bounded lazy eviction removes the 32 older rows via supershare_redemption_age and leaves
      // (codeId, targetKey) occupying its primary key when consume() executes.
      const seed = db.prepare(
        'INSERT INTO supershare_redemptions (code_id, idempotency_key, plan, created_at) VALUES (?, ?, ?, ?)',
      )
      for (let i = 0; i < 32; i += 1) {
        seed.run(codeId, i.toString(16).padStart(32, '0'), 'month', staleBeforeTarget)
      }
      // Seed the stale target row with a distinct plan so the assertion proves both plan and created_at update.
      seed.run(codeId, targetKey, 'long_term', targetExpiredAt)
      expect(db.prepare('SELECT COUNT(*) AS count FROM supershare_redemptions').get()).toEqual({ count: 33 })

      const attempt = { now, codeHash, source: 'a', idempotencyKey: targetKey }
      expect(s.redeemCode(attempt)).toEqual({ status: 'redeemed', plan: 'month' })
      expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(1)

      // Exactly 1 remaining row with updated plan/created_at proves the target row was updated in place
      // rather than evicted before INSERT (which would leave 1 older row + 1 newly inserted row = 2 rows).
      expect(
        db.prepare('SELECT code_id, idempotency_key, plan, created_at FROM supershare_redemptions').all(),
      ).toEqual([{ code_id: codeId, idempotency_key: targetKey, plan: 'month', created_at: now }])

      expect(s.redeemCode({ ...attempt, now: now + 86_399, source: 'b' })).toEqual({
        status: 'redeemed',
        plan: 'month',
      })
      expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(1)
    } finally {
      db.close()
    }
  })
})

describe('SuperShare revocation deduplication and schema invariants', () => {
  it('short-circuits duplicate revocations read-only without emitting duplicate audit logs', () => {
    const executedSql: string[] = []
    const { db, store: s } = createInMemorySuperShareStoreWithDb({
      onSqlExec: (query) => {
        executedSql.push(query.trimStart().toUpperCase())
      },
    })
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const { batch } = s.createCodes({ ...input, count: 1 }, now)
      const codeId = s.listBatchCodes(batch.id, null)!.items[0]!.id
      const revokeEvents = () =>
        logSpy.mock.calls
          .map(([line]) => JSON.parse(String(line)) as { event?: string; target?: unknown })
          .filter(entry => entry.event === 'supershare_code_revoked')

      expect(s.revokeCodes({ code_id: codeId })).toBe('revoked')
      expect(revokeEvents()).toEqual([{ event: 'supershare_code_revoked', target: { code_id: codeId } }])

      executedSql.length = 0
      expect(s.revokeCodes({ code_id: codeId })).toBe('already_revoked')
      expect(executedSql.length).toBeGreaterThan(0)
      expect(executedSql.every(q => q.startsWith('SELECT'))).toBe(true)
      expect(revokeEvents()).toHaveLength(1)

      expect(s.revokeCodes({ batch_id: batch.id })).toBe('revoked')
      expect(revokeEvents()).toHaveLength(2)

      executedSql.length = 0
      expect(s.revokeCodes({ batch_id: batch.id })).toBe('already_revoked')
      expect(executedSql.length).toBeGreaterThan(0)
      expect(executedSql.every(q => q.startsWith('SELECT'))).toBe(true)
      expect(revokeEvents()).toHaveLength(2)

      const missingId = '00000000-0000-4000-8000-000000000000'
      executedSql.length = 0
      expect(s.revokeCodes({ code_id: missingId })).toBe('not_found')
      expect(s.revokeCodes({ batch_id: missingId })).toBe('not_found')
      expect(executedSql.every(q => q.startsWith('SELECT'))).toBe(true)
      expect(revokeEvents()).toHaveLength(2)
    } finally {
      logSpy.mockRestore()
      db.close()
    }
  })

  it('enforces structural SQLite CHECK invariants without encoding configurable write limits', () => {
    const { db, store: s } = createInMemorySuperShareStoreWithDb()
    try {
      const { batch } = s.createCodes({ ...input, count: 1 }, now)
      const codeId = s.listBatchCodes(batch.id, null)!.items[0]!.id

      const insertBatch = db.prepare(
        `INSERT INTO supershare_batches
         (id, plan, code_count, max_uses, total_used_count, expires_at, revoked, note, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
      )
      const badBatches: Array<readonly [string, number, number, number, number | null, number, number]> = [
        ['year', 1, 1, 0, null, 0, now],
        ['month', 0, 1, 0, null, 0, now],
        ['month', 1, 0, 0, null, 0, now],
        ['month', 1, 1, -1, null, 0, now],
        ['month', 1, 1, 0, 0, 0, now],
        ['month', 1, 1, 0, null, 2, now],
        ['month', 1, 1, 0, null, 0, -1],
      ]
      for (const [idx, row] of badBatches.entries()) {
        expect(() => insertBatch.run(`bad-batch-${idx}`, row[0], row[1], row[2], row[3], row[4], row[5], null, row[6])).toThrow(
          /CHECK constraint failed/,
        )
      }

      // Values above current write limits remain valid at the schema boundary.
      expect(() =>
        insertBatch.run('large-historical-batch', 'long_term', MAX_CODES + 1, MAX_USES + 1, 0, null, 0, null, now),
      ).not.toThrow()

      const insertCode = db.prepare(
        `INSERT INTO supershare_codes (id, batch_id, seq, code_hash, preview, used_count, revoked, last_redeemed_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
      )
      const badCodes: Array<readonly [number, number, number, number | null]> = [
        [0, 0, 0, null],
        [2, -1, 0, null],
        [3, 0, 2, null],
        [4, 0, 0, -1],
      ]
      for (const [idx, row] of badCodes.entries()) {
        expect(() =>
          insertCode.run(`bad-code-${idx}`, batch.id, row[0], `hash-${idx}`, 'WS-••••-0000', row[1], row[2], row[3]),
        ).toThrow(/CHECK constraint failed/)
      }

      const insertRedemption = db.prepare(
        `INSERT INTO supershare_redemptions (code_id, idempotency_key, plan, created_at) VALUES (?, ?, ?, ?)`,
      )
      expect(() => insertRedemption.run(codeId, 'a'.repeat(32), 'year', now)).toThrow(/CHECK constraint failed/)
      expect(() => insertRedemption.run(codeId, 'b'.repeat(32), 'month', -1)).toThrow(/CHECK constraint failed/)
      expect(() => insertRedemption.run(codeId, 'c'.repeat(32), 'long_term', now)).not.toThrow()
    } finally {
      db.close()
    }
  })
})

describe('SuperShare admin routes', () => {
  it('paginates batch codes past MAX_CODES with explicit null first-page cursors and rejects malformed cursors', async () => {
    const ctx = environment()
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const loginRes = await ctx.post('admin/login', { password: ctx.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''

      // Seed a historical batch with codes beyond MAX_CODES to ensure read pagination stays
      // decoupled from the write-side batch creation limit.
      const { batch } = ctx.supershare.createCodes({ ...input, count: 1 }, now)
      for (const seq of [MAX_CODES + 1, MAX_CODES + 2]) {
        const code = generateCode()
        ctx.db
          .prepare('INSERT INTO supershare_codes (id, batch_id, seq, code_hash, preview) VALUES (?, ?, ?, ?, ?)')
          .run(
            `00000000-0000-4000-8000-${String(seq).padStart(12, '0')}`,
            batch.id,
            seq,
            hashCode(code),
            'WS-••••-' + code.slice(-4),
          )
      }

      const listSpy = vi.spyOn(ctx.supershare, 'listBatchCodes')
      const getCodes = (query = '') =>
        handleWorkerFetch(
          new Request(`${origin}/v1/admin/supershare/batches/${batch.id}/codes${query}`, {
            headers: { Cookie: cookie },
          }),
          ctx.env,
          { nowSec: () => now },
        )

      const firstRes = await getCodes()
      expect(firstRes.status).toBe(200)
      expect(listSpy).toHaveBeenLastCalledWith(batch.id, null)
      expect(((await firstRes.json()) as CodePage<CodePreview>).items.map(item => item.seq)).toEqual([
        1,
        MAX_CODES + 1,
        MAX_CODES + 2,
      ])

      const beyondLimitRes = await getCodes(`?after=${MAX_CODES + 1}`)
      expect(beyondLimitRes.status).toBe(200)
      expect(listSpy).toHaveBeenLastCalledWith(batch.id, MAX_CODES + 1)
      const beyondPage = (await beyondLimitRes.json()) as CodePage<CodePreview>
      expect(beyondPage.items.map(item => item.seq)).toEqual([MAX_CODES + 2])
      expect(beyondPage.nextCursor).toBeNull()

      const pastEndRes = await getCodes(`?after=${Number.MAX_SAFE_INTEGER}`)
      expect(pastEndRes.status).toBe(200)
      expect(listSpy).toHaveBeenLastCalledWith(batch.id, Number.MAX_SAFE_INTEGER)
      expect(await pastEndRes.json()).toEqual({ items: [], nextCursor: null })

      const callsBeforeInvalid = ctx.codeCalls.mock.calls.length
      for (const bad of ['', '0', '-1', '01', '1.5', '1e2', ' 1 ', 'abc', '9007199254740992']) {
        const res = await getCodes(`?after=${encodeURIComponent(bad)}`)
        expect(res.status).toBe(400)
        expect(await res.json()).toEqual({ error: 'invalid_cursor' })
      }
      expect(ctx.codeCalls).toHaveBeenCalledTimes(callsBeforeInvalid)
    } finally {
      logSpy.mockRestore()
      ctx.close()
    }
  })

  it('paginates batches via HTTP after cursors with tied timestamps and rejects malformed batch cursors before DO RPC', async () => {
    const ctx = environment()
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const loginRes = await ctx.post('admin/login', { password: ctx.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''

      const created = Array.from({ length: 27 }, () => ctx.supershare.createCodes(input, now))
      const listSpy = vi.spyOn(ctx.supershare, 'listCodeBatches')
      const getBatches = (query = '') =>
        handleWorkerFetch(
          new Request(`${origin}/v1/admin/supershare/batches${query}`, {
            headers: { Cookie: cookie },
          }),
          ctx.env,
          { nowSec: () => now },
        )

      const firstRes = await getBatches()
      expect(firstRes.status).toBe(200)
      expect(listSpy).toHaveBeenLastCalledWith(null)
      const firstPage = (await firstRes.json()) as CodePage<CodeBatch>
      expect(firstPage.items).toHaveLength(25)
      const boundary = firstPage.items.at(-1)!
      expect(firstPage.nextCursor).toBe(`${now}:${boundary.id}`)

      const secondRes = await getBatches(`?after=${encodeURIComponent(firstPage.nextCursor!)}`)
      expect(secondRes.status).toBe(200)
      expect(listSpy).toHaveBeenLastCalledWith({ created_at: now, id: boundary.id })
      const secondPage = (await secondRes.json()) as CodePage<CodeBatch>
      expect(secondPage.items).toHaveLength(2)
      expect(secondPage.nextCursor).toBeNull()
      expect(firstPage.items.concat(secondPage.items).map(b => b.id)).toEqual(
        created
          .map(item => item.batch.id)
          .sort()
          .reverse(),
      )

      const validId = boundary.id
      const callsBeforeInvalid = ctx.codeCalls.mock.calls.length
      for (const bad of [
        '',
        'bad',
        String(now),
        `${now}:not-a-uuid`,
        `-1:${validId}`,
        `9007199254740992:${validId}`,
        `${now}:${validId}:extra`,
        `${now}:${validId.toUpperCase()}`,
      ]) {
        const res = await getBatches(`?after=${encodeURIComponent(bad)}`)
        expect(res.status).toBe(400)
        expect(await res.json()).toEqual({ error: 'invalid_cursor' })
      }
      expect(ctx.codeCalls).toHaveBeenCalledTimes(callsBeforeInvalid)
    } finally {
      logSpy.mockRestore()
      ctx.close()
    }
  })

  it('keeps duplicate admin revoke requests idempotent with 200 while rejecting invalid targets with 400 and missing targets with 404', async () => {
    const ctx = environment()
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {})
    try {
      const loginRes = await ctx.post('admin/login', { password: ctx.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''
      const { csrfToken } = await loginRes.json() as { csrfToken: string }
      const revoke = (target: Record<string, unknown>) =>
        ctx.post('admin/supershare/revoke', target, { Cookie: cookie, 'X-CSRF-Token': csrfToken })

      const { batch } = ctx.supershare.createCodes({ ...input, count: 1 }, now)
      const codeId = ctx.supershare.listBatchCodes(batch.id, null)!.items[0]!.id
      const revokeEvents = () =>
        logSpy.mock.calls
          .map(([line]) => JSON.parse(String(line)) as { event?: string })
          .filter(entry => entry.event === 'supershare_code_revoked')

      const callsBeforeInvalid = ctx.codeCalls.mock.calls.length
      for (const badTarget of [
        {},
        { batch_id: batch.id, code_id: codeId },
        { batch_id: 'not-a-uuid' },
        { code_id: 'not-a-uuid' },
        { batch_id: batch.id.toUpperCase() },
        { batch_id: batch.id, extra: true },
        { other: batch.id },
      ]) {
        const invalidRes = await revoke(badTarget)
        expect(invalidRes.status).toBe(400)
        expect(await invalidRes.json()).toEqual({ error: 'invalid_target' })
      }
      expect(ctx.codeCalls).toHaveBeenCalledTimes(callsBeforeInvalid)
      expect(revokeEvents()).toHaveLength(0)

      const firstCode = await revoke({ code_id: codeId })
      expect(firstCode.status).toBe(200)
      expect(await firstCode.json()).toEqual({ ok: true })
      const repeatCode = await revoke({ code_id: codeId })
      expect(repeatCode.status).toBe(200)
      expect(await repeatCode.json()).toEqual({ ok: true })
      expect(revokeEvents()).toHaveLength(1)

      const firstBatch = await revoke({ batch_id: batch.id })
      expect(firstBatch.status).toBe(200)
      expect(await firstBatch.json()).toEqual({ ok: true })
      const repeatBatch = await revoke({ batch_id: batch.id })
      expect(repeatBatch.status).toBe(200)
      expect(await repeatBatch.json()).toEqual({ ok: true })
      expect(revokeEvents()).toHaveLength(2)

      const missingId = '00000000-0000-4000-8000-000000000000'
      for (const missingTarget of [{ batch_id: missingId }, { code_id: missingId }]) {
        const missingRes = await revoke(missingTarget)
        expect(missingRes.status).toBe(404)
        expect(await missingRes.json()).toEqual({ error: 'not_found' })
      }
      expect(revokeEvents()).toHaveLength(2)
    } finally {
      logSpy.mockRestore()
      ctx.close()
    }
  })
})

describe('trusted ingress', () => {
  // RFC 3849 and RFC 5737 examples exercise equivalent textual encodings.
  /* eslint-disable sonarjs/no-hardcoded-ip */
  it('only trusts an exact peer, including mapped and expanded forms', () => {
    const source = (peer: string, forwarded: string, trusted = proxy) =>
      requestSource(
        new Request(origin, {
          headers: { 'CF-Connecting-IP': peer, 'X-Windshare-Source-Ip': forwarded },
        }),
        trusted,
      )
    expect(source('2001:0db8:1:0:0:0:0:1', '192.0.2.1')).toEqual({ ok: true, key: '192.0.2.1' })
    expect(source('2001:db8:1::2', 'invalid')).toEqual({ ok: true, key: '2001:0db8:0001:0000::/64' })
    expect(source('::ffff:192.0.2.1', '192.0.2.2', '192.0.2.1')).toEqual({ ok: true, key: '192.0.2.2' })
    for (const bad of ['127.1', '010.0.0.1', '1.2.3.256', '[::1]', '::1%lo', '::1,::2', '']) {
      expect(source(bad, '::1').ok).toBe(false)
      expect(source(proxy, bad).ok).toBe(false)
    }
    expect(source(proxy, '::1', 'invalid')).toMatchObject({
      ok: false,
      status: 503,
      error: 'service_unavailable',
      reason: 'invalid_trusted_proxy_config',
    })
  })

  /* eslint-enable sonarjs/no-hardcoded-ip */
  it('fails closed on all three metered routes, logs sanitized source failures, and keeps proxied clients independent', async () => {
    const { wallCalls, codeCalls, post, close } = environment()
    const peer = { 'CF-Connecting-IP': proxy }
    const data = { code: generateCode() }
    const errorLog = vi.spyOn(console, 'error').mockImplementation(() => {})
    const warnLog = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const meteredRoutes = [
        ['/v1/supershare/redeem', 'supershare/redeem', data],
        ['/v1/admin/login', 'admin/login', {}],
        ['/v1/donations/crypto-intents', 'donations/crypto-intents', { amountUsd: '5' }],
      ] as const
      for (const [route, path, body] of meteredRoutes) {
        expect((await post(path, body, peer)).status).toBe(503)
        expect((await post(path, body, { ...peer, 'X-Windshare-Source-Ip': 'bad-forwarded-ip' })).status).toBe(400)
        expect((await post(path, body, { 'CF-Connecting-IP': 'bad-peer-ip' })).status).toBe(400)
        expect(
          errorLog.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>),
        ).toContainEqual({
          event: 'donation.request_source_rejected',
          route,
          reason: 'proxy_source_missing',
          status: 503,
        })
        const warnings = warnLog.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>)
        expect(warnings).toContainEqual({
          event: 'donation.request_source_rejected',
          route,
          reason: 'invalid_forwarded_address',
          status: 400,
        })
        expect(warnings).toContainEqual({
          event: 'donation.request_source_rejected',
          route,
          reason: 'invalid_peer_address',
          status: 400,
        })
      }

      const misconfigured = environment({ TRUSTED_PROXY_IPS: '2001:db8:1::1/64' })
      try {
        expect((await misconfigured.post('supershare/redeem', data, peer)).status).toBe(503)
      } finally {
        misconfigured.close()
      }
      expect(
        errorLog.mock.calls.map(([line]) => JSON.parse(String(line)) as Record<string, unknown>),
      ).toContainEqual({
        event: 'donation.request_source_rejected',
        route: '/v1/supershare/redeem',
        reason: 'invalid_trusted_proxy_config',
        status: 503,
      })

      const rawLogs = JSON.stringify([...errorLog.mock.calls, ...warnLog.mock.calls])
      for (const sensitive of [proxy, 'bad-forwarded-ip', 'bad-peer-ip', '2001:db8:1::1/64']) {
        expect(rawLogs).not.toContain(sensitive)
      }

      expect(wallCalls).not.toHaveBeenCalled()
      expect(codeCalls).not.toHaveBeenCalled()
      const redeem = (ip: string) => post('supershare/redeem', data, { ...peer, 'X-Windshare-Source-Ip': ip })
      for (let i = 0; i < 12; i++) expect((await redeem('2001:db8:2::1')).status).toBe(400)
      const blocked = await redeem('2001:db8:2::2')
      expect(blocked.status).toBe(429)
      expect(blocked.headers.get('Retry-After')).toBe('5')
      expect((await redeem('2001:db8:3::2')).status).toBe(400)
      expect(wallCalls).not.toHaveBeenCalled()
    } finally {
      errorLog.mockRestore()
      warnLog.mockRestore()
      close()
    }
  })

  it('normalizes DONATE_PUBLIC_ORIGIN for proxied admin login and mutations and blocks empty Origin bypasses', async () => {
    const trailingSlash = environment({ DONATE_PUBLIC_ORIGIN: ` ${publicOrigin.toUpperCase()}/ ` })
    try {
      const loginRes = await trailingSlash.post('admin/login', { password: trailingSlash.env.DONATE_ADMIN_PASSWORD })
      expect(loginRes.status).toBe(200)
      const cookie = (loginRes.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''
      const { csrfToken } = await loginRes.json() as { csrfToken: string }

      const mutateRes = await trailingSlash.post('admin/supershare/codes', input, {
        Cookie: cookie,
        'X-CSRF-Token': csrfToken,
      })
      expect(mutateRes.status).toBe(201)
    } finally {
      trailingSlash.close()
    }

    const emptyPublic = environment({ DONATE_PUBLIC_ORIGIN: '' })
    try {
      const directLogin = await emptyPublic.post(
        'admin/login',
        { password: emptyPublic.env.DONATE_ADMIN_PASSWORD },
        { Origin: origin },
      )
      expect(directLogin.status).toBe(200)
      const cookie = (directLogin.headers.get('set-cookie') ?? '').split(';', 1)[0] ?? ''
      const { csrfToken } = await directLogin.json() as { csrfToken: string }

      for (const badOrigin of ['', '   ']) {
        const loginBlocked = await emptyPublic.post(
          'admin/login',
          { password: emptyPublic.env.DONATE_ADMIN_PASSWORD },
          { Origin: badOrigin },
        )
        expect(loginBlocked.status).toBe(403)
        expect(await loginBlocked.json()).toEqual({ error: 'forbidden_origin' })

        const mutateBlocked = await emptyPublic.post('admin/supershare/codes', input, {
          Origin: badOrigin,
          Cookie: cookie,
          'X-CSRF-Token': csrfToken,
        })
        expect(mutateBlocked.status).toBe(403)
        expect(await mutateBlocked.json()).toEqual({ error: 'forbidden_origin' })
      }
    } finally {
      emptyPublic.close()
    }
  })
})
