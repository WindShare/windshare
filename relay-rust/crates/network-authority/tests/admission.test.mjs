import assert from 'node:assert/strict';
import test from 'node:test';
import { authorityBursts, fixture } from './local-worker.mjs';

test('route, session and body checks precede the authority and keep CORS on rejections', async t => {
  const { mf, worker } = await fixture(t, {}, { testControl: true, burst: 1 });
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
  for (const path of ['/v1/accounts/ticket', '/v1/accounts/profile/email']) {
    assert.equal((await post(path)).status, 403, path);
  }
  for (const path of ['/v1/device/preview', '/v1/device/approve', '/v1/admin/login']) {
    const response = await worker.fetch(origin + path, {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
    });
    assert.equal(response.status, 403, path);
  }
  assert.equal(await forwarded(), 0, 'invalid routes and credentials');
  assert.equal((await post('/v1/node/usage', ' '.repeat(512 * 1024 + 1))).status, 413);
  assert.equal(await forwarded(), 0);
  assert.equal((await post('/v1/accounts/login')).status, 400);
  const limited = await post('/v1/accounts/login');
  assert.equal(limited.status, 429);
  assert.equal(limited.headers.get('Retry-After'), String(authorityBursts.simple.period));
  assert.equal(limited.headers.get('Access-Control-Allow-Origin'), origin);
  assert.equal((await post('/v1/accounts')).status, 400);
  assert.equal(await forwarded(), 2);
});
