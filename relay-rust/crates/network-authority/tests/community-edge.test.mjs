import assert from 'node:assert/strict';
import { createHash, createPublicKey, generateKeyPairSync, sign } from 'node:crypto';
import test from 'node:test';
import { derivePasswordVerifier, fixture } from './local-worker.mjs';

const OPERATOR_VERIFIER = derivePasswordVerifier('admin', 'operator', 'Operator-Password-2026!');

function signedGossip(relayEndpoint, overrides = {}) {
  const { privateKey } = generateKeyPairSync('ed25519');
  const rawPublic = createPublicKey(privateKey).export({ type: 'spki', format: 'der' }).subarray(-32);
  const now = Math.floor(Date.now() / 1000);
  const payload = Buffer.from(JSON.stringify({
    version: 2,
    platform: 'native',
    node_key: rawPublic.toString('base64url'),
    node_id: createHash('sha256').update('windshare/node-identity/v1\0').update(rawPublic).digest('base64url'),
    relay_endpoint: relayEndpoint,
    services: { relay: true, stun: true },
    public_relay: { state: 'enabled', anonymous: true },
    stun: ['stun:' + new URL(relayEndpoint).host.split(':')[0] + ':3478'],
    zone: 'global',
    region: 'jp-tokyo',
    provider: 'volunteer',
    operator: 'community-op',
    public_capacity_bytes_per_second: 5_000_000,
    issued_at: now - 30,
    expires_at: now + 3600,
    ...overrides,
  }));
  const domain = overrides._domain ?? 'windshare/node-gossip/v1\0';
  return {
    nodeKey: rawPublic.toString('base64url'),
    envelope: {
      version: 2,
      descriptor: payload.toString('base64url'),
      signature: sign(null, Buffer.concat([Buffer.from(domain), payload]), privateKey).toString('base64url'),
    },
  };
}

test('GET /v1/admin/community verifies admin session and aggregates gossip peers without DO writes', async t => {
  const peerA = signedGossip('wss://community-a.example/v2/ws');
  const peerARotated = signedGossip('wss://community-a.example/v2/ws', {
    issued_at: Math.floor(Date.now() / 1000) - 5,
  });
  const peerIp = signedGossip('wss://1.1.1.1/v2/ws', {
    stun: ['stun:1.1.1.1:3478'],
    public_capacity_bytes_per_second: 3_125_000,
    region: 'sg-sin',
  });
  const liveRejected = signedGossip('wss://spoof.example/v2/ws', {
    _domain: 'windshare/node-descriptor/v2\0',
  });

  let relaySeedStatus = 200;
  const { worker, mf, requests, enrollment } = await fixture(t, {}, {
    activeNode: true,
    testControl: true,
    outbound: async (_request, url) => {
      if (url.href === 'https://active.example/discovery/v1/peers') {
        return Response.json([peerA.envelope, liveRejected.envelope]);
      }
      if (url.href === 'https://relay.example/discovery/v1/peers') {
        if (relaySeedStatus === 503) return new Response('unavailable', { status: 503 });
        if (relaySeedStatus === 404) return new Response('not found', { status: 404 });
        return Response.json([peerA.envelope, peerARotated.envelope, peerIp.envelope]);
      }
      return undefined;
    },
  });

  const internalBlocked = await worker.fetch('https://localhost/internal/community/seeds', {
    headers: { Origin: 'https://localhost' },
  });
  assert.equal(internalBlocked.status, 404, 'internal seed endpoint must stay unreachable at edge');

  const unauth = await worker.fetch('https://localhost/v1/admin/community', {
    headers: { Origin: 'https://localhost' },
  });
  assert.equal(unauth.status, 403);
  assert.equal((await unauth.json()).reason, 'administrator_session');
  assert.equal(requests.length, 0, 'unauthenticated read must not probe seeds');

  const crossOrigin = await worker.fetch('https://localhost/v1/admin/community', {
    headers: { Origin: 'https://evil.example' },
  });
  assert.equal(crossOrigin.status, 403);

  const init = await worker.fetch('https://localhost/v1/admin/initialize', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Origin: 'https://localhost' },
    body: JSON.stringify({
      username: 'operator',
      password_verifier: OPERATOR_VERIFIER,
      token: 'local-initialization-token',
    }),
  });
  assert.equal(init.status, 200);
  const cookie = init.headers.get('set-cookie').split(';')[0];
  const { csrf } = await init.json();

  // Trigger bundled directory import (loads active-edge) and enroll a second official node.
  const consoleRes = await worker.fetch('https://localhost/v1/admin/console', {
    headers: { Origin: 'https://localhost', Cookie: cookie },
  });
  assert.equal(consoleRes.status, 200);
  const enrollRes = await worker.fetch('https://localhost/v1/admin/nodes', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Origin: 'https://localhost',
      Cookie: cookie,
      'X-CSRF-Token': csrf,
    },
    body: JSON.stringify(enrollment),
  });
  assert.equal(enrollRes.status, 200);

  const namespace = await mf.getDurableObjectNamespace('AUTHORITY', 'authority');
  const authority = namespace.get(namespace.idFromName('network-authority-v1'));
  await authority.fetch('https://authority/__test/sql-writes/reset', { method: 'POST' });

  const sampleRes = await worker.fetch('https://localhost/v1/admin/community', {
    headers: { Origin: 'https://localhost', Cookie: cookie },
  });
  assert.equal(sampleRes.status, 200);
  assert.equal(sampleRes.headers.get('cache-control'), 'no-store');
  const writes = await (await authority.fetch('https://authority/__test/sql-writes')).json();
  assert.deepEqual(writes, { queries: 0, rowsWritten: 0 }, 'community sampling must perform zero DO SQLite writes');

  const snapshot = await sampleRes.json();
  assert.equal(snapshot.total_seed_count, 2);
  assert.equal(snapshot.seeds.length, 2);
  const activeSeed = snapshot.seeds.find(s => s.alias === 'active-edge');
  const relaySeed = snapshot.seeds.find(s => s.alias === 'test-node');
  assert.equal(activeSeed.status, 'ok');
  assert.equal(activeSeed.valid_count, 1);
  assert.equal(activeSeed.rejected_count, 1);
  assert.equal(relaySeed.status, 'ok');
  assert.equal(relaySeed.valid_count, 3);

  // Distinct node keys on the same hostname both remain visible with matching observer counts.
  assert.equal(snapshot.peers.length, 3);
  assert.equal(snapshot.peers[0].node_key, peerA.nodeKey);
  assert.equal(snapshot.peers[0].relay, 'https://community-a.example');
  assert.deepEqual(snapshot.peers[0].observed_by, ['active-edge', 'test-node']);
  assert.equal(snapshot.peers[0].capacity_mbps, 40);
  assert.ok(snapshot.peers.some(p => p.node_key === peerARotated.nodeKey && p.relay === 'https://community-a.example'));
  const ipPeer = snapshot.peers.find(p => p.node_key === peerIp.nodeKey);
  assert.equal(ipPeer.relay, 'https://1.1.1.1');
  assert.equal(ipPeer.ip_literal, true);
  assert.deepEqual(ipPeer.observed_by, ['test-node']);
  for (const seed of snapshot.seeds) {
    const observed = snapshot.peers.filter(p => p.observed_by.includes(seed.alias)).length;
    assert.equal(observed, seed.valid_count);
  }

  // Partial failure: 503 classifies as unreachable, 404 classifies as invalid_response.
  relaySeedStatus = 503;
  const partialRes = await worker.fetch('https://localhost/v1/admin/community', {
    headers: { Origin: 'https://localhost', Cookie: cookie },
  });
  assert.equal(partialRes.status, 200);
  const partial = await partialRes.json();
  assert.equal(partial.seeds.find(s => s.alias === 'test-node').status, 'unreachable');
  assert.equal(partial.peers.length, 1);

  relaySeedStatus = 404;
  const invalidRes = await worker.fetch('https://localhost/v1/admin/community', {
    headers: { Origin: 'https://localhost', Cookie: cookie },
  });
  assert.equal(invalidRes.status, 200);
  const invalid = await invalidRes.json();
  assert.equal(invalid.seeds.find(s => s.alias === 'test-node').status, 'invalid_response');
  assert.equal(invalid.peers.length, 1);
});
