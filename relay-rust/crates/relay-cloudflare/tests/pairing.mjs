import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Miniflare } from 'miniflare';
import { connect, exchange } from '../../pairing-cloudflare/tests/client.mjs';

const site = 'https://127.0.0.1';
const mount = '/v2/pairing';
const discovery = '/.well-known/windshare';
const bearer = key => ({ Authorization: 'Bearer ' + key });

export function pairingContracts({ options, origin, password }) {
  async function host(t, budgets) {
    const mf = new Miniflare(options(password, origin, site, true, undefined, budgets));
    t.after(() => mf.dispose());
    const bindings = await mf.getBindings('relay');
    const access = bindings.ACCESS.getByName('authority');
    const shard = bindings.PAIRING.getByName('self-hosted-v1');
    const read = async name => (await access.fetch('https://internal/__test/' + name)).json();
    const fetch = (path, headers) => mf.dispatchFetch(site + mount + '/' + path, {
      headers: { Upgrade: 'websocket', ...headers },
    });
    async function advance(now) {
      for (const object of [shard, access]) {
        const result = await object.fetch('https://internal/__test/now', {
          method: 'POST', body: JSON.stringify({ now }),
        });
        assert.equal(result.status, 200);
      }
    }
    return { mf, fetch, read, advance };
  }

  test('pickup discovery and admission stay on the deployed frontend', async t => {
    const { mf, fetch, read } = await host(t, { RELAY_BURSTS: 1 });
    const alias = 'https://other.example';
    assert.deepEqual((await (await mf.dispatchFetch(site + discovery)).json()).pairing, { '/': mount });
    assert.equal((await (await mf.dispatchFetch(alias + discovery)).json()).pairing, undefined);
    assert.equal((await mf.dispatchFetch(alias + mount + '/join', { headers: { Upgrade: 'websocket' } })).status, 404);
    assert.equal((await mf.dispatchFetch(site + '/internal/authorize-pairing', { method: 'POST' })).status, 404);
    assert.equal((await mf.dispatchFetch(site + mount + '/sender')).status, 426);
    assert.equal((await fetch('join?slot=123')).status, 404);
    assert.equal((await fetch('join', { Origin: alias })).status, 403);
    assert.equal((await fetch('join', bearer('bad'))).status, 403);
    assert.equal((await fetch('sender', { 'X-Windshare-Pairing': 'forged' })).status, 403);
    assert.equal((await fetch('sender', bearer('wsak_' + 'A'.repeat(43)))).status, 429);
    const receiver = await connect(fetch, 'join', { Origin: site });
    receiver.close();
    assert.equal((await read('fetches')).fetches, 0);
  });

  test('relay-only deployments omit pickup even on the canonical relay origin', async t => {
    const configuration = options(password, origin, site);
    configuration.workers.find(w => w.config.name === 'relay').config.env.FRONTEND_URL.value = '';
    const mf = new Miniflare(configuration);
    t.after(() => mf.dispose());
    assert.equal((await (await mf.dispatchFetch(site + discovery)).json()).pairing, undefined);
    for (const role of ['sender', 'join']) {
      const result = await mf.dispatchFetch(site + mount + '/' + role, { headers: { Upgrade: 'websocket' } });
      assert.equal(result.status, 404);
    }
  });

  test('pickup leases survive wake and recheck only the issuing device', { timeout: 20_000 }, async t => {
    const { mf, fetch, read, advance } = await host(t);
    const start = Date.now();
    await advance(start);
    let cookie = '';
    const post = (path, body) => mf.dispatchFetch(origin + '/api/' + path, {
      method: 'POST', headers: { Origin: origin, Cookie: cookie, 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    const login = await post('login', { password });
    cookie = login.headers.get('Set-Cookie').split(';')[0];
    const create = async name => (await (await post('credentials', { name })).json());
    const device = await create('printer');
    const other = await create('office');
    const before = await read('changes');
    const calls = async () => (await read('fetches')).fetches;
    const initial = await calls();
    const sender = await connect(fetch, 'sender', bearer(device.access_key));
    const reserve = await exchange(sender, [1, 1, 0, 0, 0, 1, 2]);
    assert.equal(reserve[1], 0x41);
    const lease = reserve.subarray(6);
    assert.equal((await exchange(sender, [1, 2, 0, 0, 0, 2, ...lease]))[1], 0x42);
    const receiver = await connect(fetch, 'join', { Origin: site });
    const point = Buffer.alloc(32, 9);
    const incoming = await exchange(receiver, [1, 0x81, ...lease.subarray(0, 3), ...point], sender);
    assert.equal(incoming[1], 0x50);
    const route = incoming.subarray(2, -point.length);
    assert.equal((await exchange(sender, [1, 0x10, ...route, ...point], receiver))[1], 0xc1);
    assert.equal((await exchange(receiver, [1, 0x83, ...point], sender))[1], 0x51);
    assert.equal((await exchange(sender, [1, 0x11, ...route, ...Buffer.alloc(150)], receiver))[1], 0xc2);
    assert.equal((await exchange(receiver, [1, 0x85, ...point], sender))[1], 0x55);
    const renew = async n => {
      await advance(start + n * 30_000);
      assert.equal((await exchange(sender, [1, 3, 0, 0, 0, 2 + n, ...lease]))[1], 0x42);
    };
    for (let n = 1; n <= 7; n++) await renew(n);
    assert.equal(await calls(), initial + 1);
    for (let n = 8; n <= 11; n++) await renew(n);
    assert.equal(await calls(), initial + 2);
    assert.deepEqual(await read('changes'), before);
    assert.deepEqual(await read('registrations'), []);
    const revoke = await post('credentials/revoke', {
      credential_id: device.credential.credential_id, terminate_shares: false,
    });
    assert.equal(revoke.status, 200);
    assert.equal((await fetch('sender', bearer(device.access_key))).status, 403);
    const closed = new Promise(resolve => sender.addEventListener('close', resolve, { once: true }));
    for (let n = 12; n <= 16; n++) await renew(n);
    await closed;
    const replacement = await connect(fetch, 'sender', bearer(other.access_key));
    const resume = [1, 4, 0, 0, 0, 1, ...lease, 0, 0, 0, 1];
    assert.equal((await exchange(replacement, resume))[1], 0x44);
    assert.equal((await exchange(replacement, [1, 1, 0, 0, 0, 2, 1]))[1], 0x41);
    replacement.close();
  });
}
