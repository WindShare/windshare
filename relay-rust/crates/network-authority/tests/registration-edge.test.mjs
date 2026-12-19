import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import test from 'node:test';
import { fixture, registrationLimits } from './local-worker.mjs';

test('registration ingress isolates normalized sources and preserves retry advice', async t => {
  const { worker } = await fixture(t, {}, { registrationLimit: 1 });
  const secret = randomBytes(32).toString('base64url');
  const body = JSON.stringify({ intent: 'apply', client_secret: secret });
  const register = source => worker.fetch('https://localhost/v1/accounts', {
    method: 'POST', body,
    headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': source },
  });
  const first = await register('2001:db8:1::1');
  assert.equal(first.status, 200);
  const limited = await register('2001:db8:1::2');
  assert.equal(limited.status, 429);
  const fault = await limited.json();
  assert.equal(fault.kind, 'rate_limited');
  assert.equal(fault.retry_after, registrationLimits().REGISTRATION_REQUESTS.simple.period);
  assert.equal(limited.headers.get('Retry-After'), String(fault.retry_after));
  const account = (await first.json()).account;
  const refresh = await worker.fetch('https://localhost/v1/accounts/ticket', {
    method: 'POST', body: '{}',
    headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': '2001:db8:1::1', Authorization: 'Bearer ' + secret },
  });
  assert.equal(refresh.status, 200);
  assert.deepEqual((await refresh.json()).account, account);
  const retry = await register('2001:db8:2::1');
  assert.equal(retry.status, 200);
  assert.deepEqual((await retry.json()).account, account);
});

test('an unavailable edge limiter still permits idempotent registration at the authority', async t => {
  const { worker } = await fixture(t, {}, { registrationLimit: null });
  const body = JSON.stringify({ intent: 'apply', client_secret: randomBytes(32).toString('base64url') });
  const register = async () => {
    const response = await worker.fetch('https://localhost/v1/accounts', {
      method: 'POST', body, headers: { 'Content-Type': 'application/json' },
    });
    assert.equal(response.status, 200);
    return response.json();
  };
  const created = await register();
  assert.deepEqual((await register()).account, created.account);
});
