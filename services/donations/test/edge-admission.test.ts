import { randomBytes } from 'node:crypto'
import { expect, it } from 'vitest'
import type { DonationsEnv } from '../src/env'
import { handleWorkerFetch } from '../src/router'
import { createInMemoryWallStore, createUnreachableSuperShareNamespace, createWallNamespaceFromStore } from './wall-harness'

const origin = 'https://donate.example'
function fixture() {
  const store = createInMemoryWallStore()
  let calls = 0
  let now = 1_700_000_000
  const buckets: string[] = []
  const env: DonationsEnv = {
    DONATION_WALL: createWallNamespaceFromStore(store, { onCall: () => { calls++ } }),
    SUPERSHARE_CODES: createUnreachableSuperShareNamespace(),
    AFDIAN_USER_ID: 'creator',
    ALLOWED_ORIGINS: origin,
    DONATE_API_ORIGIN: origin,
    DONATE_ADMIN_PASSWORD: randomBytes(32).toString('hex'),
    DONATION_BURSTS: {
      async limit({ key }) {
        buckets.push(key)
        return { success: buckets.length === 1 }
      },
    },
  }
  function send(path: string, headers: Record<string, string> = {}, method = 'GET') {
    return handleWorkerFetch(new Request(origin + path, { headers, method }), env, { nowSec: () => now })
  }
  return { send, buckets, calls: () => calls, advance: (seconds: number) => { now += seconds } }
}

it('shares public wall reads across query strings, honors ETags and bounds explicit refreshes', async () => {
  const { send, buckets, calls, advance } = fixture()
  const path = '/v1/donations/wall'
  const initial = await send(path)
  const tag = initial.headers.get('etag') ?? ''
  expect(tag).not.toBe('')
  advance(1)
  const cached = await send(path + '?page=1', { 'If-None-Match': 'W/' + tag })
  expect(cached.status).toBe(304)
  expect(cached.headers.get('age')).toBe('1')
  expect(await (await send(path)).text()).toBe(await initial.text())
  expect(calls()).toBe(1)

  const refresh = { 'Cache-Control': 'no-cache' }
  expect((await send(path, refresh)).status).toBe(200)
  expect(calls()).toBe(2)
  expect((await send(path, refresh)).status).toBe(200)
  expect(calls()).toBe(2)
  expect(buckets).toEqual(['wall_refresh/unknown', 'wall_refresh/unknown'])
  advance(5)
  await send(path)
  expect(calls()).toBe(3)

  const cold = fixture()
  expect((await cold.send(path, { 'If-None-Match': '*' })).status).toBe(304)
  expect((await cold.send(path)).status).toBe(200)
  expect(cold.calls()).toBe(1)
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
  expect(limited.headers.get('Retry-After')).toBe('10')
  expect(calls()).toBe(1)
})
