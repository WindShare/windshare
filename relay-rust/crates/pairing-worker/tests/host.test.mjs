import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { authority } from './tickets.mjs';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Miniflare, convertV4MiniflareOptions } from 'miniflare';
import { unstable_readConfig } from 'wrangler';

const root = fileURLToPath(new URL('../../', import.meta.url));
const config = unstable_readConfig({ config: root + 'pairing-worker/wrangler.toml' });
const [burst] = config.ratelimits;
const origin = config.vars.ALLOWED_ORIGINS.split(',')[0];

function host(t, className = 'PairingObject', bindings = {}) {
  const module = (path, type = 'ESModule') => ({ type, path: root + path });
  const mf = new Miniflare(convertV4MiniflareOptions({
    modulesRoot: root, compatibilityDate: config.compatibility_date,
    compatibilityFlags: config.compatibility_flags,
    modules: [
      ...(className !== 'PairingObject' ? [module('pairing-worker/tests/host.mjs')] : []),
      module('pairing-worker/entry.mjs'), module('pairing-worker/build/index.js'),
      module('pairing-worker/build/index_bg.wasm', 'CompiledWasm'),
      module('pairing-cloudflare/object.mjs'), module('pairing-cloudflare/storage.mjs'),
    ],
    bindings: { ...config.vars, ...bindings },
    ratelimits: { PAIRING_BURSTS: { namespace_id: burst.namespace_id, simple: burst.simple } },
    durableObjects: { PAIRING: { className, useSQLite: true } },
  }));
  t.after(() => mf.dispose());
  return (path, headers) => mf.dispatchFetch('https://api.ourworld.top/v1/pairing/' + path, {
    headers: { Upgrade: 'websocket', ...headers },
  });
}

async function connect(fetch, path, headers = {}) {
  const response = await fetch(path, headers);
  assert.equal(response.status, 101);
  const ws = response.webSocket;
  ws.accept();
  return ws;
}

function read(ws) {
  return new Promise((resolve, reject) => {
    const message = event => { cleanup(); resolve(Buffer.from(event.data)); };
    const close = () => { cleanup(); reject(new Error('closed before frame')); };
    function cleanup() {
      ws.removeEventListener('message', message);
      ws.removeEventListener('close', close);
    }
    ws.addEventListener('message', message);
    ws.addEventListener('close', close);
  });
}

function exchange(ws, bytes, target = ws) {
  const result = read(target);
  ws.send(Uint8Array.from(bytes));
  return result;
}

test('official pickup pins the network release authority', () => {
  const release = JSON.parse(readFileSync(new URL('../../../../deploy/network/release.json', import.meta.url)));
  assert.equal(config.vars.AUTHORITY_ROOT, release.authority.root);
});

for (const className of ['PairingObject', 'ColdPairing']) {
  test('account leases survive signing rotation on ' + className, { timeout: 15000 }, async t => {
    const keys = authority();
    const fetch = host(t, className, { AUTHORITY_ROOT: keys.root });
    const old = keys.issue(1);
    const next = keys.issue(2);
    assert.equal((await fetch('join', old)).status, 403);
    assert.equal((await fetch('sender', authority().issue(3))).status, 403);
    assert.equal((await fetch('sender', keys.issue(3, { until: Math.floor(Date.now() / 1000) - 1 }))).status, 403);
    assert.equal((await fetch('sender', keys.issue(3, { domain: 'account-ticket' }))).status, 403);
    const first = await connect(fetch, 'sender', old);
    const reserve = await exchange(first, [1, 1, 0, 0, 0, 1, 2]);
    assert.equal(reserve[1], 0x41);
    const lease = reserve.subarray(6);
    assert.equal((await exchange(first, [1, 2, 0, 0, 0, 2, ...lease]))[1], 0x42);
    const closed = new Promise(resolve => first.addEventListener('close', resolve, { once: true }));
    const second = await connect(fetch, 'sender', next);
    await closed;
    const stale = await fetch('sender', old);
    assert.equal(stale.status, 409);
    assert.equal(stale.headers.get('X-Windshare-Error'), 'generation_mismatch');
    assert.equal((await fetch('sender', keys.issue(2))).status, 403);
    const resume = [1, 4, 0, 0, 0, 1, ...lease, 0, 0, 0, 1];
    const anonymous = await connect(fetch, 'sender');
    assert.equal((await exchange(anonymous, resume))[1], 0x44);
    assert.equal((await exchange(second, resume))[1], 0x42);
    assert.equal((await exchange(second, [1, 3, 0, 0, 0, 2, ...lease]))[1], 0x42);
    anonymous.close();
    second.close();
  });
}

test('edge refuses untrusted browser origins, credentials and foreign routes', async t => {
  const fetch = host(t);
  assert.equal((await fetch('join', { Origin: 'https://untrusted.test' })).status, 403);
  assert.equal((await fetch('sender', { Authorization: 'Bearer invalid' })).status, 403);
  assert.equal((await fetch('join?code=invalid')).status, 404);
  assert.equal((await fetch('other')).status, 404);
});

test('failure to attach a reservation suppresses the reply and recovers capacity', { timeout: 10000 }, async t => {
  const fetch = host(t, 'FailedAttachment');
  const sender = await connect(fetch, 'sender');
  await assert.rejects(exchange(sender, [1, 1, 0, 0, 0, 1, 1]), /closed before frame/);
  const replacement = await connect(fetch, 'sender');
  for (let id = 1; id <= 4; id++) {
    assert.equal((await exchange(replacement, [1, 1, 0, 0, 0, id, 1]))[1], 0x41);
  }
  replacement.close();
});

test('an immutable socket tag alone cannot renew a lease after wake', { timeout: 10000 }, async t => {
  const fetch = host(t, 'MissingAttachment');
  const sender = await connect(fetch, 'sender');
  const reserve = await exchange(sender, [1, 1, 0, 0, 0, 1, 1]);
  const lease = reserve.subarray(6);
  assert.equal((await exchange(sender, [1, 2, 0, 0, 0, 2, ...lease]))[1], 0x42);
  await assert.rejects(exchange(sender, [1, 3, 0, 0, 0, 3, ...lease]), /closed before frame/);
  const replacement = await connect(fetch, 'sender');
  const resumed = await exchange(replacement, [1, 4, 0, 0, 0, 1, ...lease, 0, 0, 0, 1]);
  assert.equal(resumed[1], 0x42);
  replacement.close();
});

test('failed activation exposes no reply and leaves no resumable lease', { timeout: 10000 }, async t => {
  const fetch = host(t, 'FailedCommit');
  const sender = await connect(fetch, 'sender');
  const reserve = await exchange(sender, [1, 1, 0, 0, 0, 1, 1]);
  const lease = reserve.subarray(6);
  await assert.rejects(exchange(sender, [1, 2, 0, 0, 0, 2, ...lease]), /closed before frame/);
  const replacement = await connect(fetch, 'sender');
  const resumed = await exchange(replacement, [1, 4, 0, 0, 0, 1, ...lease, 0, 0, 0, 1]);
  assert.deepEqual([...resumed], [1, 0x44, 0, 0, 0, 1, 1]);
  replacement.close();
});

for (const cold of [false, true]) {
  test('anonymous pickup routes and closes in order' + (cold ? ' across wake' : ''), { timeout: 15000 }, async t => {
    const fetch = host(t, cold ? 'ColdPairing' : 'PairingObject');
    const sender = await connect(fetch, 'sender', { 'X-Windshare-Pairing': 'forged' });
    const rejected = await exchange(sender, [1, 1, 0, 0, 0, 1, 2]);
    assert.deepEqual([...rejected], [1, 0x44, 0, 0, 0, 1, 3]);
    const reserve = await exchange(sender, [1, 1, 0, 0, 0, 2, 1]);
    assert.equal(reserve[1], 0x41);
    const lease = reserve.subarray(6);
    const slot = lease.subarray(0, 3);
    assert.equal((await exchange(sender, [1, 2, 0, 0, 0, 3, ...lease]))[1], 0x42);
    const receiver = await connect(fetch, 'join', { Origin: origin });
    const point = Buffer.alloc(32, 9);
    const incoming = await exchange(receiver, [1, 0x81, ...slot, ...point], sender);
    assert.equal(incoming[1], 0x50);
    const route = incoming.subarray(2, -point.length);
    const answer = await exchange(sender, [1, 0x10, ...route, ...point], receiver);
    assert.equal(answer[1], 0xc1);
    assert.equal((await exchange(receiver, [1, 0x83, ...point], sender))[1], 0x51);
    const body = Buffer.alloc(200, 15);
    const delivery = await exchange(sender, [1, 0x11, ...route, ...body], receiver);
    assert.equal(delivery[1], 0xc2);
    assert.ok(delivery.subarray(2).equals(body));
    assert.equal((await exchange(receiver, [1, 0x85, ...point], sender))[1], 0x55);
    assert.equal((await exchange(sender, [1, 5, 0, 0, 0, 4, ...lease]))[1], 0x43);
    const retry = await connect(fetch, 'join', { Origin: origin });
    assert.deepEqual([...(await exchange(retry, [1, 0x81, ...slot, ...point]))], [1, 0xc4, 1]);
    sender.close();
  });
}
