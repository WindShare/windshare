import assert from 'node:assert/strict';
import test from 'node:test';
import { derivePasswordVerifier, edgeLimits, fixture } from './local-worker.mjs';

test('route, session and body checks precede the authority and keep CORS on rejections', async t => {
  const { mf, worker } = await fixture(t, {}, { testControl: true, windowBudgets: { AUTHORITY_BURSTS: 1 } });
  const namespace = await mf.getDurableObjectNamespace('AUTHORITY', 'authority');
  const object = namespace.get(namespace.idFromName('network-authority-v1'));
  const forwarded = async () => (await object.fetch('https://authority/__test/forwarded')).json();
  const origin = 'https://localhost';
  const headers = { Origin: origin, 'CF-Connecting-IP': '192.0.2.15', 'Content-Type': 'application/json' };
  const post = (path, body = '{}') => worker.fetch(origin + path, { method: 'POST', headers, body });
  for (const [path, status] of [
    ['/missing', 404], ['/v1/admin/missing', 404], ['/v1/admin/nodes/extra/segments', 404],
    ['/v1/admin/console', 403], ['/v1/admin/community', 403],
  ]) {
    const response = await worker.fetch(origin + path, { headers });
    assert.equal(response.status, status, path);
    assert.equal(response.headers.get('Access-Control-Allow-Origin'), origin);
    assert.equal(response.headers.get('Cache-Control'), 'no-store');
  }
  for (const path of ['/v1/accounts/ticket', '/v1/accounts/pairing-ticket', '/v1/accounts/profile/email']) {
    assert.equal((await post(path)).status, 403, path);
  }
  for (const path of ['/v1/device/preview', '/v1/device/approve', '/v1/admin/login']) {
    const response = await worker.fetch(origin + path, {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
    });
    assert.equal(response.status, 403, path);
  }
  for (const contentType of [
    [['Content-Type', 'Application/JSON; charset=utf-8'], ['Content-Type', 'text/plain']],
    [['Content-Type', 'application/json; charset="unterminated']],
    [['Content-Type', 'application/json; charset=']],
  ]) {
    const response = await worker.fetch(origin + '/v1/accounts/login', {
      method: 'POST',
      headers: [['Origin', origin], ['CF-Connecting-IP', '192.0.2.15'], ...contentType],
      body: '{}',
    });
    assert.equal(response.status, 415);
    assert.equal(response.headers.get('Access-Control-Allow-Origin'), origin);
    assert.equal(response.headers.get('Cache-Control'), 'no-store');
    assert.deepEqual(await response.json(), { kind: 'json_required' });
  }
  assert.equal(await forwarded(), 0, 'invalid routes and credentials');
  assert.equal((await post('/v1/node/usage', ' '.repeat(512 * 1024 + 1))).status, 413);
  assert.equal(await forwarded(), 0);
  const admitted = await worker.fetch(origin + '/v1/accounts/login', {
    method: 'POST',
    headers: { ...headers, 'Content-Type': 'Application/JSON;; profile=v1~beta; note="a,b;c"' },
    body: '{}',
  });
  assert.equal(admitted.status, 400);
  const limited = await post('/v1/accounts/login');
  assert.equal(limited.status, 429);
  assert.equal(limited.headers.get('Retry-After'), String(edgeLimits().AUTHORITY_BURSTS.simple.period));
  assert.equal(limited.headers.get('Access-Control-Allow-Origin'), origin);
  assert.equal((await post('/v1/accounts')).status, 400);
  assert.equal(await forwarded(), 2);
});

test('an administrator can sign out after the console read budget is exhausted', async t => {
  const messages = [];
  const { worker } = await fixture(t, {}, {
    windowBudgets: { AUTHORITY_BURSTS: 1 }, handleStructuredLogs: ({ message }) => messages.push(message),
  });
  const origin = 'https://localhost';
  const headers = { Origin: origin, 'CF-Connecting-IP': '192.0.2.15', 'Content-Type': 'application/json' };
  const username = 'local-operator';
  const login = await worker.fetch(origin + '/v1/admin/initialize', {
    method: 'POST', headers, body: JSON.stringify({
      username, token: 'local-initialization-token',
      password_verifier: derivePasswordVerifier('admin', username, 'Local-P2-validation-2026'),
    }),
  });
  assert.equal(login.status, 200);
  const session = { ...headers, Cookie: login.headers.get('Set-Cookie').split(';')[0] };
  const read = () => worker.fetch(origin + '/v1/admin/console', { headers: session });
  const dashboard = await read();
  assert.equal(dashboard.status, 200);
  const { csrf } = await dashboard.json();
  assert.equal((await read()).status, 429);
  assert.equal((await worker.fetch(origin + '/v1/admin/accounts', { headers: session })).status, 429);
  const logout = () => worker.fetch(origin + '/v1/admin/logout', {
    method: 'POST', headers: { ...session, 'X-CSRF-Token': csrf }, body: '{}',
  });
  const signedOut = await logout();
  assert.equal(signedOut.status, 200);
  assert.match(signedOut.headers.get('Set-Cookie'), /Max-Age=0/);
  assert.equal((await logout()).status, 429);
  // Check after the fixture drains the Worker log stream.
  t.after(() => {
    const rejections = messages.filter(line => line.includes('"authority_edge_throttled"')).map(line => JSON.parse(line).fields);
    assert.deepEqual(rejections.map(({ bucket, operation, rejected }) => [bucket, operation, rejected]), [
      ['admin', 'admin_console', 1],
      ['admin', 'admin_list_accounts', 1],
      ['admin_logout', 'admin_logout', 1],
    ]);
  });
});
