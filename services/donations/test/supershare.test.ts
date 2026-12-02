import { createHash, randomBytes } from 'node:crypto'
import { describe, expect, it, vi } from 'vitest'
import type { DonationsEnv } from '../src/env'
import { handleWorkerFetch } from '../src/router'
import { requestSource } from '../src/source'
import { canonicalCode, displayCode, generateCode, hashCode, hashSource } from '../src/supershare/code'
import { createInMemoryWallStoreWithDb, createWallNamespaceFromStore } from './wall-harness'

const now = 1_800_000_000
const origin = 'https://donate.windshare.cc'
const publicOrigin = 'https://donate.ourworld.top'
const proxy = '2001:db8:1::1'
const input = { plan: 'month' as const, count: 1, max_uses: 2, expires_at: null, note: null }

function environment() {
  const { store, db } = createInMemoryWallStoreWithDb()
  const calls = vi.fn()
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(store, { onCall: calls }),
    AFDIAN_USER_ID: '',
    ALLOWED_ORIGINS: publicOrigin,
    DONATE_API_ORIGIN: origin,
    DONATE_PUBLIC_ORIGIN: publicOrigin,
    TRUSTED_PROXY_IPS: proxy,
    DONATE_ADMIN_PASSWORD: randomBytes(24).toString('hex'),
    NOWPAYMENTS_API_KEY: 'test',
    NOWPAYMENTS_IPN_SECRET: 'test',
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
  return { db, store, env, calls, post }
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

  it('replays exactly 24 hours, even across revocation, and evicts stale rows and buckets', () => {
    const { db, store } = createInMemoryWallStoreWithDb()
    const s = store.supershare
    const { batch, codes } = s.createCodes(input, now)
    const codeHash = hashCode(canonicalCode(codes[0])!)
    const attempt = { now, codeHash, sourceBucket: hashSource('a'), idempotencyKey: 'a' }
    const success = { status: 'redeemed', plan: 'month' }
    expect(s.redeemCode(attempt)).toEqual(success)
    expect(s.redeemCode({ ...attempt, now: now + 86399 })).toEqual(success)
    expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(1)
    expect(s.redeemCode({ ...attempt, now: now + 86400 })).toEqual(success)
    expect(s.listCodeBatches(null).items[0]?.total_used_count).toBe(2)
    s.revokeCodes({ batch_id: batch.id })
    expect(s.redeemCode({ ...attempt, now: now + 86401 })).toEqual(success)
    expect(s.redeemCode({ ...attempt, now: now + 172800, sourceBucket: hashSource('b') }).status).toBe(
      'invalid',
    )
    expect(db.prepare('SELECT * FROM supershare_redemptions').all()).toHaveLength(0)
    expect(
      db.prepare('SELECT * FROM rate_limits WHERE bucket_key LIKE ?').all('%' + hashSource('a')),
    ).toHaveLength(0)
    db.close()
  })

  it('orders pages by export sequence and stores only a hash and four-character suffix', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    const s = store.supershare
    const { codes, batch } = s.createCodes({ ...input, count: 100, expires_at: now + 1 }, now)
    let after = 0
    do {
      const page = s.listBatchCodes(batch.id, after)!
      for (const item of page.items) {
        expect(item.seq).toBe(++after)
        const full = codes[item.seq - 1]!
        expect(item.preview).toBe('WS-••••-' + full.slice(-4))
        expect(item).not.toHaveProperty('code_hash')
        const stored = JSON.stringify(db.prepare('SELECT * FROM supershare_codes WHERE id=?').get(item.id))
        expect(stored).not.toContain(full)
        expect(stored).not.toContain(canonicalCode(full))
      }
      expect(page.nextCursor).toBe(after === 100 ? null : String(after))
    } while (after < 100)
    expect(
      s.redeemCode({
        codeHash: hashCode(canonicalCode(codes[0])!),
        idempotencyKey: null,
        sourceBucket: 'test',
        now: now + 1,
      }).status,
    ).toBe('invalid')
    db.close()
  })

  it('pages tied timestamps without repeating batches and omits secrets from audit logs', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    const s = store.supershare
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
        sourceBucket: hashSource(proxy),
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

  it('rejects malformed requests at the edge and maps storage failures to unavailable', async () => {
    const { store, db, calls, post } = environment()
    const code = generateCode()
    for (const data of [{ code: 'bad' }, { code, extra: true }, { code: [] }]) {
      expect(await (await post('supershare/redeem', data)).json()).toEqual({ error: 'supershare_code_invalid' })
    }
    expect((await post('supershare/redeem', { code }, { 'Idempotency-Key': 'a,b' })).status).toBe(400)
    expect((await post('supershare/redeem', { code: 'a'.repeat(1025) })).status).toBe(413)
    expect(calls).not.toHaveBeenCalled()
    vi.spyOn(store.supershare, 'redeemCode').mockImplementation(() => {
      throw new Error('overloaded')
    })
    const res = await post('supershare/redeem', { code })
    expect(res.status).toBe(503)
    expect(res.headers.get('Cache-Control')).toBe('no-store')
    expect(await res.json()).toEqual({ error: 'service_unavailable' })
    db.close()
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
    expect(source(proxy, '::1', 'invalid')).toMatchObject({ status: 503 })
  })

  /* eslint-enable sonarjs/no-hardcoded-ip */
  it('fails closed on all three metered routes and keeps proxied clients independent', async () => {
    const { db, calls, post } = environment()
    const peer = { 'CF-Connecting-IP': proxy }
    const data = { code: generateCode() }
    for (const [path, body] of [
      ['supershare/redeem', data],
      ['admin/login', {}],
      ['donations/crypto-intents', { amountUsd: '5' }],
    ] as const) {
      expect((await post(path, body, peer)).status).toBe(503)
      expect((await post(path, body, { ...peer, 'X-Windshare-Source-Ip': 'bad' })).status).toBe(400)
    }
    expect(calls).not.toHaveBeenCalled()
    const redeem = (ip: string) => post('supershare/redeem', data, { ...peer, 'X-Windshare-Source-Ip': ip })
    for (let i = 0; i < 12; i++) expect((await redeem('2001:db8:2::1')).status).toBe(400)
    const blocked = await redeem('2001:db8:2::2')
    expect(blocked.status).toBe(429)
    expect(blocked.headers.get('Retry-After')).toBe('5')
    expect((await redeem('2001:db8:3::2')).status).toBe(400)
    db.close()
  })
})
