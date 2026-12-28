import assert from 'node:assert/strict';
import test from 'node:test';
import { cloudflareClient } from './cloudflare.mjs';
import { changedTURNBinding } from './turn.mjs';

const config = { accountId: 'a'.repeat(32), workerName: 'private-relay', apiToken: 'private-deployment-token' };
const reply = (status, body) => new Response(JSON.stringify(body), { status });

test('account and Worker reads send bounded, nonredirecting authenticated requests', async () => {
  const calls = [];
  const client = cloudflareClient({
    ...config, fetchImpl: async (url, options) => {
      calls.push({ url, options });
      return reply(200, { success: true, result: { subdomain: 'owner', bindings: [], enabled: true, previews_enabled: false } });
    },
  });
  assert.equal(await client.subdomain(), 'owner');
  assert.deepEqual((await client.settings()).bindings, []);
  assert.equal((await client.route()).enabled, true);
  assert.deepEqual(calls.map(call => new URL(call.url).pathname), [
    `/client/v4/accounts/${config.accountId}/workers/subdomain`,
    `/client/v4/accounts/${config.accountId}/workers/scripts/private-relay/settings`,
    `/client/v4/accounts/${config.accountId}/workers/scripts/private-relay/subdomain`,
  ]);
  for (const { options } of calls) {
    assert.equal(options.headers.Authorization, `Bearer ${config.apiToken}`);
    assert.equal(options.redirect, 'error');
    assert.ok(options.signal instanceof AbortSignal);
  }
});

test('the current deployment controls traffic even after a rollback', async () => {
  const live = { version_id: 'rollback', percentage: 100 };
  const deployments = [{ versions: [live] }, { versions: [{ version_id: 'newer', percentage: 100 }] }];
  const client = cloudflareClient({ ...config, fetchImpl: async url => {
    if (url.endsWith('/deployments')) return reply(200, { success: true, result: { deployments } });
    assert.ok(url.endsWith('/versions/rollback'));
    return reply(200, { success: true, result: { annotations: { 'workers/message': 'active release' } } });
  } });
  const active = await client.activeDeployment();
  assert.equal(active.kind, 'single');
  assert.deepEqual(await active.releaseIdentity(), { kind: 'marked', message: 'active release' });
  live.percentage = 90;
  deployments[0].versions.push({ version_id: 'other', percentage: 10 });
  assert.deepEqual(await client.activeDeployment(), { kind: 'split-traffic' });
});

test('missing or incomplete live traffic is not an unmarked release', async () => {
  for (const deployments of [undefined, [], [{ versions: [] }], [{ versions: [{ percentage: 100 }] }],
    [{ versions: [{ percentage: 90, version_id: 'partial' }] }]]) {
    const client = cloudflareClient({ ...config, fetchImpl: async () => reply(200, { success: true, result: { deployments } }) });
    await assert.rejects(client.activeDeployment(), /active Cloudflare deployment/);
  }
});

test('TURN secret writes preserve release identity only across consecutive changes to the same code', async () => {
  const turn = { name: 'TURN_KEY', type: 'secret_text' };
  const versions = [
    { number: 3, annotations: { 'workers/triggered_by': 'secret' }, resources: { script: { etag: 'code' }, bindings: [] } },
    { number: 2, annotations: { 'workers/triggered_by': 'secret' }, resources: { script: { etag: 'code' }, bindings: [turn] } },
    { number: 1, annotations: { 'workers/message': 'verified' }, resources: { script: { etag: 'code' }, bindings: [] } },
  ];
  const deployments = versions.map((_, i) => ({ versions: [{ version_id: String(i), percentage: 100 }] }));
  const client = cloudflareClient({ ...config, fetchImpl: async url => {
    const result = url.endsWith('/deployments') ? { deployments } : versions[url.split('/').at(-1)];
    return reply(200, { success: true, result });
  } });
  const identity = async () => (await client.activeDeployment()).releaseIdentity(changedTURNBinding);
  const unmarked = { kind: 'unmarked' };
  assert.deepEqual(await identity(), { kind: 'marked', message: 'verified' });
  assert.deepEqual(await (await client.activeDeployment()).releaseIdentity(), unmarked);
  versions[0].number = 5;
  assert.deepEqual(await identity(), unmarked);
  versions[0].number = 3;
  versions[0].resources.script.etag = 'different';
  assert.deepEqual(await identity(), unmarked);
  versions[0].resources.script.etag = 'code';
  versions[1].resources.bindings = [];
  assert.deepEqual(await identity(), unmarked);
  versions[1].resources.bindings = [turn];
  deployments[1].versions = [{ version_id: '1', percentage: 90 }, { version_id: '2', percentage: 10 }];
  assert.deepEqual(await identity(), unmarked, 'a completed split ends the secret history without blocking future updates');
});

test('custom-domain lookups use the exact zone and hostname', async () => {
  const calls = [];
  const client = cloudflareClient({ ...config, fetchImpl: async url => {
    calls.push(url);
    return reply(200, { success: true, result: [] });
  } });
  await client.zone('b'.repeat(32));
  await client.domains('relay.example.com');
  assert.equal(new URL(calls[0]).pathname, '/client/v4/zones/' + 'b'.repeat(32));
  assert.equal(new URL(calls[1]).pathname, `/client/v4/accounts/${config.accountId}/workers/domains`);
  assert.equal(new URL(calls[1]).searchParams.get('hostname'), 'relay.example.com');
});

test('only a confirmed missing Worker permits initial deployment', async () => {
  const client = cloudflareClient({
    ...config, fetchImpl: async () => reply(404, { success: false, errors: [{ code: 10007 }] }),
  });
  assert.equal(await client.settings(), null);
  await assert.rejects(client.subdomain());
  await assert.rejects(client.route());
});

for (const [status, body] of [
  [401, { success: false, errors: [{ code: 10000 }] }],
  [403, { success: false, errors: [{ code: 10007 }] }],
  [404, { success: false, errors: [{ code: 7003 }] }],
  [404, { success: false, errors: [{ code: 10007 }, { code: 10000 }] }],
  [500, { success: false, errors: [{ code: 10007 }] }],
  [200, { success: false, errors: [{ code: 10007 }] }],
  [200, { success: true, result: null }],
]) {
  test(`HTTP ${status} with ${JSON.stringify(body)} cannot bootstrap or expose an API response body`, async () => {
    const client = cloudflareClient({
      ...config, fetchImpl: async () => reply(status, { ...body, messages: [config.apiToken] }),
    });
    await assert.rejects(client.settings(), error => {
      assert.ok(!error.message.includes(config.apiToken));
      return /Cloudflare request failed/.test(error.message);
    });
  });
}

test('malformed and unavailable API responses fail without mutation', async () => {
  const malformed = cloudflareClient({ ...config, fetchImpl: async () => new Response('<html>error</html>', { status: 502 }) });
  await assert.rejects(malformed.settings(), /invalid JSON/);
  const offline = cloudflareClient({ ...config, fetchImpl: async () => { throw new Error('connection lost'); } });
  await assert.rejects(offline.settings(), /connection lost/);
  assert.throws(() => cloudflareClient({ ...config, apiToken: '' }), /CLOUDFLARE_API_TOKEN/);
});
