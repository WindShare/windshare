import assert from 'node:assert/strict';
import test from 'node:test';
import { CloudflareRequestError, cloudflareClient } from './cloudflare.mjs';
import { managedTURNEnabled } from './configuration.mjs';
import { parseCreatedTURNKey, provisionTURN, turnKeyName, turnKeyPrefix } from './turn.mjs';

test('TURN key naming derives deterministic prefix and deployment-scoped name', () => {
  assert.equal(turnKeyPrefix('private-relay'), 'windshare-private-relay-');
  assert.equal(turnKeyName('private-relay', '0123456789abcdef'), 'windshare-private-relay-01234567');
});

test('parseCreatedTURNKey validates Cloudflare uid, secret, and echoed key name', () => {
  assert.deepEqual(
    parseCreatedTURNKey({ uid: '2365c96acde168a444f9c52b4397de8a', secret: 'cf-secret', name: 'windshare-app-01234567' }, 'windshare-app-01234567'),
    { uid: '2365c96acde168a444f9c52b4397de8a', secret: 'cf-secret' },
  );
  assert.throws(
    () => parseCreatedTURNKey({ uid: '2365c96acde168a444f9c52b4397de8a', key: 'wrong-field', name: 'windshare-app-01234567' }, 'windshare-app-01234567'),
    /missing or invalid secret/,
  );
  assert.throws(
    () => parseCreatedTURNKey({ uid: 'bad/uid', secret: 'cf-secret', name: 'windshare-app-01234567' }, 'windshare-app-01234567'),
    /missing or invalid uid/,
  );
  assert.throws(
    () => parseCreatedTURNKey({ uid: 'valid-uid', secret: 'cf-secret', name: 'other-key' }, 'windshare-app-01234567'),
    /unexpected name/,
  );
});

test('managed TURN preserves installed keys and reconciles only deployment-owned orphans', async () => {
  const bindings = [], keys = [{ uid: 'other', name: 'another-worker' }], calls = [];
  const client = {
    settings: async () => ({ bindings }),
    turnKeys: async () => { calls.push('list'); return keys; },
    createTURNKey: async name => { const key = { uid: 'id', secret: 'generated', name }; keys.push(key); calls.push('create'); return key; },
    deleteTURNKey: async id => { keys.splice(keys.findIndex(k => k.uid === id), 1); calls.push('delete'); },
    putSecret: async (name, text) => { assert.deepEqual(JSON.parse(text), { key_id: 'id', api_token: 'generated' }); bindings.push({ name, type: 'secret_text' }); calls.push('put'); },
    deleteSecret: async () => { bindings.length = 0; calls.push('remove'); },
  };
  const run = enabled => provisionTURN({ client, enabled, workerName: 'test', deploymentId: '0123456789', log() {} });
  keys.push({ uid: 'orphan', name: 'windshare-test-01234567' });
  await run(managedTURNEnabled({}));
  assert.deepEqual(calls.splice(0), ['list', 'delete', 'create', 'put']);
  await run(true);
  assert.deepEqual(calls, []);
  await run(managedTURNEnabled({ CLOUDFLARE_TURN_ENABLED: 'false' }));
  assert.deepEqual(calls.splice(0), ['remove', 'list', 'delete']);
  keys.push({ uid: 'unbound', name: 'windshare-test-01234567' });
  await run(false);
  assert.deepEqual(calls.splice(0), ['list', 'delete']);
  assert.deepEqual(keys.map(key => key.uid), ['other']);
  client.turnKeys = async () => { throw new Error('private request body'); };
  const warning = await run(true);
  assert.match(warning, /Cloudflare Realtime/);
  assert.doesNotMatch(warning, /private/);
});

test('managed TURN binds Cloudflare POST /calls/turn_keys secret response over cloudflareClient', async () => {
  const requests = [], events = [];
  const client = cloudflareClient({
    accountId: 'account', workerName: 'worker', apiToken: 'deployment-token',
    fetchImpl: async (url, { method = 'GET', body }) => {
      const path = new URL(url).pathname;
      const payload = body ? JSON.parse(body) : undefined;
      requests.push({ method, path, payload });
      if (path.endsWith('/settings')) return Response.json({ success: true, result: { bindings: [] } });
      if (path.endsWith('/calls/turn_keys') && method === 'GET') return Response.json({ success: true, result: [] });
      if (path.endsWith('/calls/turn_keys') && method === 'POST') {
        return Response.json({
          success: true,
          result: {
            uid: '2365c96acde168a444f9c52b4397de8a',
            name: payload.name,
            secret: 'cloudflare-turn-secret-token',
            created: '2026-12-17T04:07:40Z',
            modified: '2026-12-17T04:07:40Z',
          },
        }, { status: 201 });
      }
      if (path.endsWith('/secrets') && method === 'PUT') return Response.json({ success: true, result: { name: payload.name, type: payload.type } });
      throw new Error(`unexpected ${method} ${path}`);
    },
  });
  const warning = await provisionTURN({
    client, enabled: true, deploymentId: '0123456789abcdef', workerName: 'worker',
    log: (event, fields) => events.push([event, fields]),
  });
  assert.equal(warning, undefined);
  assert.deepEqual(events, [['turn_provisioning_ready', undefined]]);
  const secretPut = requests.find(req => req.method === 'PUT' && req.path.endsWith('/secrets'));
  assert.ok(secretPut);
  assert.equal(secretPut.payload.name, 'TURN_KEY');
  assert.equal(secretPut.payload.type, 'secret_text');
  assert.deepEqual(JSON.parse(secretPut.payload.text), {
    key_id: '2365c96acde168a444f9c52b4397de8a',
    api_token: 'cloudflare-turn-secret-token',
  });
});

test('malformed createTURNKey response rolls back the new key and surfaces a safe diagnostic', async () => {
  const deleted = [], events = [];
  const client = {
    settings: async () => ({ bindings: [] }),
    turnKeys: async () => [],
    createTURNKey: async name => ({ uid: 'new-orphan-uid', name }),
    deleteTURNKey: async id => { deleted.push(id); },
    putSecret: async () => { throw new Error('putSecret must not be called'); },
  };
  const warning = await provisionTURN({
    client, enabled: true, deploymentId: '0123456789', workerName: 'worker',
    log: (event, fields) => events.push([event, fields]),
  });
  assert.deepEqual(deleted, ['new-orphan-uid']);
  assert.match(warning, /missing or invalid secret/);
  assert.doesNotMatch(warning, /new-orphan-uid/);
  assert.deepEqual(events, [
    ['turn_key_rolled_back', undefined],
    ['turn_provisioning_skipped', { reason: warning }],
  ]);

  const foreignDeletes = [];
  const foreignWarning = await provisionTURN({
    client: {
      settings: async () => ({ bindings: [] }),
      turnKeys: async () => [],
      createTURNKey: async () => ({ uid: 'foreign-uid', secret: 'foreign-secret', name: 'another-deployment' }),
      deleteTURNKey: async id => { foreignDeletes.push(id); },
      putSecret: async () => { throw new Error('putSecret must not be called'); },
    },
    enabled: true, deploymentId: '0123456789', workerName: 'worker', log() {},
  });
  assert.deepEqual(foreignDeletes, []);
  assert.match(foreignWarning, /unexpected name/);
});

test('definitive 4xx putSecret failure rolls back the new key while preserving the primary error', async () => {
  const deleted = [], events = [];
  const client = {
    settings: async () => ({ bindings: [] }),
    turnKeys: async () => [],
    createTURNKey: async name => ({ uid: 'created-uid', secret: 'super-secret', name }),
    deleteTURNKey: async id => {
      deleted.push(id);
      throw new CloudflareRequestError(500, '9999');
    },
    putSecret: async () => { throw new CloudflareRequestError(403, '10000'); },
  };
  const warning = await provisionTURN({
    client, enabled: true, deploymentId: '0123456789', workerName: 'worker',
    log: (event, fields) => events.push([event, fields]),
  });
  assert.deepEqual(deleted, ['created-uid']);
  assert.match(warning, /HTTP 403, codes 10000/);
  assert.doesNotMatch(warning, /super-secret/);
  assert.deepEqual(events, [
    ['turn_key_rollback_failed', { reason: 'Cloudflare request failed (HTTP 500, codes 9999).' }],
    ['turn_provisioning_skipped', { reason: warning }],
  ]);
});

test('ambiguous 5xx or transport putSecret failure skips rollback to avoid deleting a bound key', async () => {
  for (const putError of [new CloudflareRequestError(502, 'none'), new Error('socket closed')]) {
    const deleted = [], events = [];
    const client = {
      settings: async () => ({ bindings: [] }),
      turnKeys: async () => [],
      createTURNKey: async name => ({ uid: 'created-uid', secret: 'super-secret', name }),
      deleteTURNKey: async id => { deleted.push(id); },
      putSecret: async () => { throw putError; },
    };
    const warning = await provisionTURN({
      client, enabled: true, deploymentId: '0123456789', workerName: 'worker',
      log: (event, fields) => events.push([event, fields]),
    });
    assert.deepEqual(deleted, []);
    assert.doesNotMatch(warning, /socket closed/);
    assert.deepEqual(events, [
      ['turn_key_rollback_skipped', { reason: 'ambiguous_secret_write' }],
      ['turn_provisioning_skipped', { reason: warning }],
    ]);
  }
});

test('an opted-out Worker without a TURN secret can deploy with no Realtime permission', async () => {
  const calls = [], events = [];
  const client = cloudflareClient({
    accountId: 'account', workerName: 'worker', apiToken: 'deployment-token',
    fetchImpl: async (url, { method }) => {
      const path = new URL(url).pathname;
      calls.push([method, path]);
      if (path.endsWith('/settings')) return Response.json({ success: true, result: { bindings: [] } });
      return Response.json({ success: false, errors: [{ code: 10000 }] }, { status: 403 });
    },
  });
  const warning = await provisionTURN({ client, enabled: false, deploymentId: '0123456789', workerName: 'worker',
    log: (event, fields) => events.push([event, fields]) });
  assert.equal(warning, undefined);
  assert.deepEqual(events, [['turn_provisioning_skipped', { reason: 'disabled' }]]);
  assert.deepEqual(calls, [
    ['GET', '/client/v4/accounts/account/workers/scripts/worker/settings'],
    ['GET', '/client/v4/accounts/account/calls/turn_keys'],
  ]);
});

test('a known orphan that cannot be deleted reports incomplete cleanup', async () => {
  const deletes = [], events = [];
  const client = {
    settings: async () => ({ bindings: [] }),
    turnKeys: async () => [{ uid: 'owned', name: 'windshare-worker-01234567' }],
    deleteTURNKey: async id => {
      deletes.push(id);
      throw new CloudflareRequestError(403, '10000');
    },
  };
  const warning = await provisionTURN({ client, enabled: false, deploymentId: '0123456789', workerName: 'worker',
    log: (event, fields) => events.push([event, fields]) });
  assert.deepEqual(deletes, ['owned']);
  assert.match(warning, /cleanup is incomplete/);
  assert.match(warning, /HTTP 403/);
  assert.doesNotMatch(warning, /CLOUDFLARE_TURN_ENABLED/);
  assert.deepEqual(events, [['turn_provisioning_skipped', { reason: warning }]]);
});

test('unverified Worker bindings leave TURN keys untouched', async () => {
  for (const settings of [null, {}]) {
    for (const enabled of [true, false]) {
      let listed = false;
      const client = { settings: async () => settings, turnKeys: async () => { listed = true; return []; } };
      const warning = await provisionTURN({ client, enabled, deploymentId: '0123456789', workerName: 'worker', log() {} });
      assert.equal(listed, false);
      assert.match(warning, /bindings/);
    }
  }
});
