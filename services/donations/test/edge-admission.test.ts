import { randomBytes } from 'node:crypto'
import { join } from 'node:path'
import { expect, it, vi } from 'vitest'
import { unstable_readConfig } from 'wrangler'
import type { DonationsEnv } from '../src/env'
import { handleWorkerFetch } from '../src/router'
import { preparePublicSubmission } from '../src/wall/review'
import { createInMemoryWallStore, createUnreachableSuperShareNamespace, createWallNamespaceFromStore } from './wall-harness'

const origin = 'https://donate.example'
function fixture() {
  const store = createInMemoryWallStore()
  let calls = 0
  const now = 1_700_000_000
  const buckets = new Set<string>()
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(store, { onCall: () => { calls++ } }),
    SUPERSHARE_CODES: createUnreachableSuperShareNamespace(),
    AFDIAN_USER_ID: 'creator',
    ALLOWED_ORIGINS: origin,
    DONATE_API_ORIGIN: origin,
    DONATE_ADMIN_PASSWORD: randomBytes(32).toString('hex'),
    DONATION_BURSTS: {
      async limit({ key }) {
        const success = !buckets.has(key)
        buckets.add(key)
        return { success }
      },
    },
  }
  function send(path: string, headers: Record<string, string> = {}, method = 'GET', body: string | null = null) {
    return handleWorkerFetch(new Request(origin + path, { headers, method, body }), env, { nowSec: () => now })
  }
  return { send, calls: () => calls, store, now, password: env.DONATE_ADMIN_PASSWORD, resetWindow: () => buckets.clear() }
}

it('allows a verified logout even when dashboard requests are throttled', async () => {
  const { send, password, resetWindow } = fixture()
  const login = await send('/v1/admin/login', { Origin: origin, 'Content-Type': 'application/json' }, 'POST', JSON.stringify({ password }))
  expect(login.status).toBe(200)
  const cookie = login.headers.get('Set-Cookie')!.split(';')[0]!
  const { csrfToken } = await login.json() as { csrfToken: string }
  const session = () => send('/v1/admin/session', { Cookie: cookie })
  expect((await session()).status).toBe(200)
  expect((await session()).status).toBe(429)
  const logout = await send('/v1/admin/logout', { Cookie: cookie, Origin: origin, 'X-CSRF-Token': csrfToken }, 'POST')
  expect(logout.status).toBe(200)
  expect(logout.headers.get('Set-Cookie')).toContain('Max-Age=0')
  resetWindow()
  expect((await session()).status).toBe(401)
})

it('shares the admin budget but batches denials by operation without recording identifiers', async () => {
  const { send, calls } = fixture()
  const cookie = randomBytes(32).toString('base64url')
  const headers = { Cookie: '__Host-windshare_donate_admin=' + cookie }
  const batchId = '7a77e799-b684-44cc-8624-b66030c91614'
  const messages: string[] = []
  vi.spyOn(console, 'info').mockImplementation((line: string) => { messages.push(line) })

  expect((await send('/v1/admin/session', headers)).status).toBe(401)
  const list = () => send('/v1/admin/donations', headers)
  for (let i = 0; i < 100; i++) expect((await list()).status).toBe(429)
  expect((await send(`/v1/admin/supershare/batches/${batchId}/codes`, headers)).status).toBe(429)
  expect((await list()).status).toBe(429)
  expect(calls()).toBe(1)
  const rejections = messages.map(line => JSON.parse(line)).filter(entry => entry.event === 'donation_edge_throttled')
  expect(rejections.map(({ bucket, operation, rejected }) => [bucket, operation, rejected])).toEqual([
    ['admin', 'list_donations', 1],
    ['admin', 'list_supershare_codes', 1],
    ['admin', 'list_donations', 100],
  ])
  expect(messages.join('')).not.toContain(batchId)
  expect(messages.join('')).not.toContain(cookie)
})

it('revalidates wall reads after another Worker handles a private donation update', async () => {
  const { send, store, now } = fixture()
  const path = '/v1/donations/wall'
  const donation = {
    provider: 'kofi' as const, externalId: 'receipt', submission: preparePublicSubmission('Alice', null),
    amountMinor: 1000, currency: 'USD', minorDigits: 2, donatedAt: now,
  }
  store.commitDonation(donation, now)
  const initial = await send(path)
  expect(await initial.text()).toContain('Alice')
  const validator = { 'If-None-Match': 'W/' + initial.headers.get('etag') }
  expect((await send(path, validator)).status).toBe(304)

  // A webhook in a different isolate only changes the shared Durable Object.
  store.commitDonation({ ...donation, submission: { kind: 'private' } }, now)
  const revalidated = await send(path, validator)
  expect(revalidated.status).toBe(200)
  expect(revalidated.headers.get('etag')).not.toBe(initial.headers.get('etag'))
  expect(await revalidated.text()).not.toContain('Alice')
  expect(await (await send(path)).text()).not.toContain('Alice')
})

it('discards unknown operations and invalid sessions before invoking the singleton', async () => {
  const { send, calls } = fixture()
  const session = '/v1/admin/session'
  const cookie = '__Host-windshare_donate_admin='
  const headers = { Cookie: cookie + 'A'.repeat(43) }
  expect((await send('/v1/admin/missing', headers)).status).toBe(404)
  expect((await send('/v1/admin/supershare/batches/invalid/codes', headers)).status).toBe(404)
  expect((await send('/v1/admin/donations/bad/visibility', headers, 'POST')).status).toBe(404)
  expect((await send('/v1/admin/logout', { ...headers, Origin: origin }, 'POST')).status).toBe(403)
  expect((await send(session)).status).toBe(401)
  expect((await send(session, { Cookie: cookie + 'invalid' })).status).toBe(401)
  expect(calls()).toBe(0)
  expect((await send(session, headers)).status).toBe(401)
  const limited = await send(session, headers)
  expect(limited.status).toBe(429)
  const config = join(import.meta.dirname, '..', 'wrangler.toml')
  const limits: { name: string, simple: { period: number } }[] = unstable_readConfig({ config }).ratelimits
  const bursts = limits.find(binding => binding.name === 'DONATION_BURSTS')
  expect(limited.headers.get('Retry-After')).toBe(String(bursts?.simple.period))
  expect(calls()).toBe(1)
})
