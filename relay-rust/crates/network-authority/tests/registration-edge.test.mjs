import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import test from 'node:test';
import { edgeLimits, fixture } from './local-worker.mjs';

test('registration spends only its own source budget and preserves retry advice', async t => {
  const messages = [];
  const { worker } = await fixture(t, {}, {
    windowBudgets: { AUTHORITY_BURSTS: 1, REGISTRATION_REQUESTS: 2 },
    handleStructuredLogs: ({ message }) => messages.push(message),
  });
  const secret = randomBytes(32).toString('base64url');
  const body = JSON.stringify({ intent: 'apply', client_secret: secret });
  const register = source => worker.fetch('https://localhost/v1/accounts', {
    method: 'POST', body,
    headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': source },
  });
  const first = await register('2001:db8:1::1');
  assert.equal(first.status, 200);
  const account = (await first.json()).account;
  // An idempotent retry still spends one edge request. A second check against
  // either binding would reject this retry before the registration window fills.
  const repeated = await register('2001:db8:1::1');
  assert.equal(repeated.status, 200);
  assert.deepEqual((await repeated.json()).account, account);
  const limited = await register('2001:db8:1::2');
  assert.equal(limited.status, 429);
  const fault = await limited.json();
  assert.equal(fault.kind, 'rate_limited');
  assert.equal(fault.retry_after, edgeLimits().REGISTRATION_REQUESTS.simple.period);
  assert.equal(limited.headers.get('Retry-After'), String(fault.retry_after));
  const issue = path => worker.fetch('https://localhost/v1/accounts/' + path, {
    method: 'POST', body: '{}',
    headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': '2001:db8:1::1', Authorization: 'Bearer ' + secret },
  });
  const pickup = await issue('pairing-ticket');
  assert.equal(pickup.status, 200);
  assert.equal(pickup.headers.get('Cache-Control'), 'no-store');
  const pairing = await pickup.json();
  assert.deepEqual(Object.keys(pairing).sort(), ['certificate', 'ticket']);
  assert.equal((await issue('pairing-ticket')).status, 429);
  const refresh = await issue('ticket');
  assert.equal(refresh.status, 200);
  const session = await refresh.json();
  assert.deepEqual(session.account, account);
  assert.equal(session.certificate, pairing.certificate);
  assert.notEqual(session.ticket, pairing.ticket);
  const retry = await register('2001:db8:2::1');
  assert.equal(retry.status, 200);
  assert.deepEqual((await retry.json()).account, account);
  t.after(() => {
    const rejections = messages.filter(line => line.includes('"authority_edge_throttled"')).map(line => JSON.parse(line).fields);
    assert.deepEqual(rejections.map(({ operation, bucket, rejected }) => [operation, bucket, rejected]), [
      ['account_register', 'register', 1],
      ['account_pairing_ticket', 'pairing_ticket', 1],
    ]);
  });
});

test('an unavailable edge limiter still permits idempotent registration at the authority', async t => {
  const messages = [];
  const { worker } = await fixture(t, {}, {
    windowBudgets: { AUTHORITY_BURSTS: 1 },
    missingLimits: ['REGISTRATION_REQUESTS'],
    handleStructuredLogs: ({ message }) => messages.push(message),
  });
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
  // Both requests also succeed with a healthy binding. Verify the fallback ran.
  t.after(() => {
    const failures = messages.filter(line => line.includes('"authority_limit_unavailable"')).map(line => JSON.parse(line).fields);
    assert.deepEqual(failures.map(({ operation, decision }) => [operation, decision]), [
      ['account_register', 'defer_to_authority'],
      ['account_register', 'defer_to_authority'],
    ]);
  });
});
