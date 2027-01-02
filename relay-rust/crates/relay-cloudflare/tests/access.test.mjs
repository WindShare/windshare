import { execFile } from 'node:child_process';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { setTimeout as delay } from 'node:timers/promises';
import assert from 'node:assert/strict';
import { createHash, randomBytes } from 'node:crypto';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Miniflare, Log, LogLevel, convertV4MiniflareOptions } from 'miniflare';
import { unstable_readConfig } from 'wrangler';
import { withRateLimitWindow } from '../../../tests/rate-limit-window.mjs';
import { pairingContracts } from './pairing.mjs';

const execFileAsync = promisify(execFile);
const root = fileURLToPath(new URL('../', import.meta.url));
const relayBursts = unstable_readConfig({ config: join(root, 'wrangler.toml') })
  .ratelimits.find(binding => binding.name === 'RELAY_BURSTS');
const repositoryRoot = fileURLToPath(new URL('../../../../', import.meta.url));
const origin = 'https://localhost';
const password = 'local-access-integration-password';
const GO_CLIENT_PACKAGE = './relay-rust/tests/_goclient';
const GO_CLIENT_BUILD_TIMEOUT_MS = 180_000;
const GO_CLIENT_RUN_TIMEOUT_MS = 45_000;
const GO_CLIENT_TEST_TIMEOUT_MS = GO_CLIENT_BUILD_TIMEOUT_MS + GO_CLIENT_RUN_TIMEOUT_MS + 15_000;
const GO_CLIENT_MAX_BUFFER_BYTES = 128 * 1024;

function localGoEnv() {
  return { ...process.env, GOTOOLCHAIN: 'local', GOWORK: 'off' };
}

// Compile _goclient outside the runtime timeout so cold module downloads and
// uncached Go builds cannot falsely trip the protocol scenario's 45s liveness cap.
async function buildGoClient() {
  const directory = await mkdtemp(join(tmpdir(), 'windshare-goclient-'));
  const binary = join(directory, process.platform === 'win32' ? 'goclient.exe' : 'goclient');
  const cleanup = () => rm(directory, { recursive: true, force: true, maxRetries: 3 });
  try {
    await execFileAsync('go', ['build', '-o', binary, GO_CLIENT_PACKAGE], {
      cwd: repositoryRoot,
      env: localGoEnv(),
      timeout: GO_CLIENT_BUILD_TIMEOUT_MS,
      windowsHide: true,
    });
    return { binary, cleanup };
  } catch (error) {
    await cleanup();
    throw error;
  }
}
const encode = bytes => Buffer.from(bytes).toString('base64url');
const digest = value => encode(createHash('sha256').update(value).digest());
const claimant = () => {
  const secret = randomBytes(32);
  return { claim_secret: encode(secret), claim_digest: digest(secret) };
};
function options(ownerPassword = password, consoleOrigin = origin, relayOrigin = 'https://127.0.0.1', faults = false, turn = undefined, windowBudgets) {
  const shared = { compatibilityDate: '2026-10-17',
    compatibilityFlags: ['web_socket_auto_reply_to_close'], modulesRoot: join(root, '..') };
  const module = (path, type = 'ESModule') => ({ type, path: join(root, path) });
  return convertV4MiniflareOptions({ log: new Log(LogLevel.ERROR), workers: [
    { ...shared, name: 'relay',
      modules: withRateLimitWindow([
        ...(faults ? [module('tests/access-host.mjs')] : []),
        module('entry.mjs'), module('build/index.js'), module('build/index_bg.wasm', 'CompiledWasm'),
        module('../pairing-cloudflare/object.mjs'), module('../pairing-cloudflare/storage.mjs'),
      ], windowBudgets),
      ratelimits: { RELAY_BURSTS: { namespace_id: relayBursts.namespace_id, simple: relayBursts.simple } },
      bindings: { OWNER_PASSWORD: ownerPassword, CONSOLE_ORIGIN: consoleOrigin, RELAY_URL: relayOrigin, FRONTEND_URL: relayOrigin,
        ...(turn ? { TURN_KEY: JSON.stringify({key_id:'fixture',api_token:'test-token'}) } : {}),
        ...(turn && faults ? { TURN_TEST_TIME: Date.UTC(2035, 0, 1, 12, 30) } : {}) },
      ...(turn ? { outboundService: turn } : {}),
      durableObjects: { SHARES: { className: 'ShareRelayObject', useSQLite: true },
        PAIRING: { className: 'PairingObject', useSQLite: true },
        ACCESS: { className: 'AccessObject', useSQLite: true } } },
    { ...shared, name: 'console', modules: [module('console-entry.mjs')], bindings: { CONSOLE_ORIGIN: consoleOrigin },
      serviceBindings: { RELAY: 'relay' } },
  ] });
}

pairingContracts({ options, origin, password });

test('console static assets and non-API routes bypass AccessObject and cache only hashed bundles', { timeout: 30_000 }, async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const relayWorker = await mf.getWorker('relay');
  for (const worker of [consoleWorker, relayWorker]) {
    const page = await worker.fetch(origin + '/');
    assert.equal(page.status, 200);
    assert.equal(page.headers.get('Cache-Control'), 'no-store');
    assert.match(page.headers.get('Content-Security-Policy'), /frame-ancestors 'none'/);
    assert.equal(page.headers.get('X-Content-Type-Options'), 'nosniff');
    assert.equal(page.headers.get('Referrer-Policy'), 'no-referrer');
    assert.equal(page.headers.get('Cross-Origin-Opener-Policy'), 'same-origin');
    const html = await page.text();
    const assetPath = html.match(/src="(\/assets\/[^"]+)"/)?.[1];
    assert(assetPath, 'expected hashed asset path in console HTML');
    const bundle = await worker.fetch(origin + assetPath);
    assert.equal(bundle.status, 200);
    assert.equal(bundle.headers.get('Cache-Control'), 'public, max-age=31536000, immutable');
    assert.equal((await worker.fetch(origin + '/missing')).status, 404);
    assert.equal((await worker.fetch(origin + '/', { method: 'POST' })).status, 405);
  }
  assert.equal((await consoleWorker.fetch(origin + '/api/missing')).status, 404);
  const duplicateType = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST',
    headers: [['Content-Type', 'Application/JSON; charset=utf-8'], ['Content-Type', 'text/plain']],
    body: '{}',
  });
  assert.equal(duplicateType.status, 415);
  assert.deepEqual(await duplicateType.json(), { error: 'json_required' });
  assert.equal((await consoleWorker.fetch(origin + '/api/session')).status, 401);
  assert.equal((await consoleWorker.fetch(origin + '/api/enrollments', {
    headers: { Cookie: '__Host-windshare_admin=invalid' },
  })).status, 401);
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  assert.deepEqual(await (await authority.fetch('https://internal/__test/fetches')).json(), { fetches: 0 });
  assert.equal((await authority.fetch(origin + '/')).status, 404);
});

test('edge rejects malformed credentials and isolates TURN, console and logout bursts', async t => {
  const messages = [];
  const mf = new Miniflare({
    ...options(password, origin, 'https://127.0.0.1', true, () => Response.error(), { RELAY_BURSTS: 1 }),
    handleStructuredLogs: ({ message }) => messages.push(message),
  });
  t.after(() => mf.dispose());
  const relay = await mf.getWorker('relay');
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const fetches = async () => (await (await authority.fetch('https://internal/__test/fetches')).json()).fetches;
  const headers = { 'CF-Connecting-IP': '192.0.2.20' };
  const issue = key => relay.fetch('https://127.0.0.1/v2/turn/credentials', {
    method: 'POST', headers: { ...headers, Authorization: 'Bearer ' + key },
  });
  assert.equal((await issue('invalid')).status, 403);
  assert.equal(await fetches(), 0);
  const key = 'wsak_' + encode(randomBytes(32));
  assert.equal((await issue(key)).status, 403);
  const limited = await issue(key);
  assert.equal(limited.status, 429);
  assert.equal(limited.headers.get('Retry-After'), String(relayBursts.simple.period));
  assert.equal(await fetches(), 1);
  const login = await relay.fetch(origin + '/api/login', {
    method: 'POST', headers: { ...headers, Origin: origin, 'Content-Type': 'application/json' },
    body: JSON.stringify({ password }),
  });
  assert.equal(login.status, 200);
  const session = { ...headers, Cookie: login.headers.get('Set-Cookie').split(';')[0] };
  const read = () => relay.fetch(origin + '/api/session', { headers: session });
  assert.equal((await read()).status, 200);
  assert.equal((await read()).status, 429);
  assert.equal((await relay.fetch(origin + '/api/turn/status', { headers: session })).status, 429);
  for (const action of ['toggle', 'limits']) {
    assert.equal((await relay.fetch(origin + '/api/turn/' + action, {
      method: 'POST', headers: { ...session, Origin: origin, 'Content-Type': 'application/json' }, body: '{}',
    })).status, 429);
  }
  const logout = () => relay.fetch(origin + '/api/logout', {
    method: 'POST', headers: { ...session, Origin: origin, 'Content-Type': 'application/json' }, body: '{}',
  });
  const signedOut = await logout();
  assert.equal(signedOut.status, 200);
  assert.match(signedOut.headers.get('Set-Cookie'), /Max-Age=0/);
  assert.equal((await logout()).status, 429);
  t.after(() => {
    const rejections = messages.filter(line => line.includes('"relay_edge_throttled"')).map(line => JSON.parse(line));
    assert.deepEqual(rejections.map(({ bucket, operation, rejected }) => [bucket, operation, rejected]), [
      ['turn', 'issue_turn_credentials', 1],
      ['console', 'admin_session', 1],
      ['console', 'turn_status', 1],
      ['console', 'turn_toggle', 1],
      ['console', 'turn_limits', 1],
      ['logout', 'admin_logout', 1],
    ]);
  });
});

test('SQLite access authority survives restart, approval retry, cancellation and password rotation', { timeout: 60_000 }, async () => {
  const mf = new Miniflare(options());
  try {
    let consoleWorker = await mf.getWorker('console');
    let cookie = '';
    const request = async (path, body, expected = 200, authenticated = false, headers = {}) => {
      const response = await consoleWorker.fetch(origin + '/api/' + path, {
        method: body === undefined ? 'GET' : 'POST',
        headers: { ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
          ...(authenticated ? { Cookie: cookie, Origin: origin } : {}), ...headers },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const raw = await response.text();
      assert.match(raw, /^\{/, path + ': ' + raw);
      const data = JSON.parse(raw);
      assert.equal(response.status, expected, JSON.stringify(data));
      return { response, data };
    };
    const discovery = await mf.dispatchFetch('https://127.0.0.1/.well-known/windshare');
    assert.equal(discovery.status, 200, await discovery.clone().text());
    assert.equal((await discovery.json()).console_url, origin);
    assert.equal((await mf.dispatchFetch('https://127.0.0.1/api/credentials')).status, 404);
    assert.equal((await consoleWorker.fetch(origin + '/internal/authorize')).status, 404);
    const page = await consoleWorker.fetch(origin + '/');
    assert.match(page.headers.get('Content-Security-Policy'), /frame-ancestors 'none'/);
    await request('credentials', undefined, 401);
    await request('credentials/revoked', undefined, 401);
    await request('login', { password }, 403);
    const login = await request('login', { password }, 200, false, { Origin: origin });
    cookie = login.response.headers.get('Set-Cookie').split(';')[0];
    assert.match(login.response.headers.get('Set-Cookie'), /HttpOnly; Secure; SameSite=Strict; Max-Age=43200/);
    await request('credentials', { name: 'cross site' }, 403, true, { Origin: 'https://127.0.0.1' });
    await request('credentials', { name: 'missing origin' }, 403, false, { Cookie: cookie });
    await request('enrollments', { device_name: 'invalid request' }, 400);

    const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
    const authorize = async (accessKey, expected) => {
      const response = await authority.fetch('https://internal/internal/authorize', {
        method: 'POST', body: JSON.stringify({ digest: digest(accessKey), share_id: encode(randomBytes(12)), epoch: '1', generation: 1, operation_id: 'test-operation' }),
      });
      assert.equal(response.status, expected, await response.text());
    };

    const first = claimant();
    const { data: pending } = await request('enrollments', { device_name: 'Laptop', claim_digest: first.claim_digest });
    const { data: retry } = await request('enrollments', { device_name: 'Laptop', claim_digest: first.claim_digest });
    assert.equal(pending.enrollment_id, retry.enrollment_id);
    const claim = { enrollment_id: pending.enrollment_id, claim_secret: first.claim_secret };
    await request('enrollments/claim', { ...claim, claim_secret: claimant().claim_secret }, 403);
    await request('enrollments/approve', { enrollment_id: pending.enrollment_id, user_code: 'wrong' }, 403, true);
    await request('enrollments/approve', { enrollment_id: pending.enrollment_id, user_code: pending.user_code }, 200, true);
    const { data: credential } = await request('enrollments/claim', claim);
    assert.equal(credential.role, 'owner');
    const { data: slow } = await request('enrollments/claim', claim, 429);
    await delay(slow.retry_after_ms);
    const { data: reclaimed } = await request('enrollments/claim', claim);
    assert.deepEqual(reclaimed, credential, 'a lost claim response must recover the same key and identifier');
    await authorize(credential.access_key, 403);
    assert.deepEqual((await request('credentials', undefined, 200, true)).data.credentials, []);
    await request('enrollments/installed', claim);
    await request('enrollments/installed', claim);
    await request('enrollments/cancel', { ...claim, claim_secret: claimant().claim_secret }, 403);

    await authorize(credential.access_key, 200);
    const { data: removal } = await request('credentials/revoke', { credential_id: credential.credential_id, terminate_shares: false }, 200, true);
    assert.deepEqual(removal.usage, { issued: 0, account_bound: 0 });
    await authorize(credential.access_key, 403);
    await request('enrollments/installed', claim, 403);

    const second = claimant();
    const { data: incomplete } = await request('enrollments', { device_name: 'Cancelled device', claim_digest: second.claim_digest });
    await request('enrollments/approve', { enrollment_id: incomplete.enrollment_id, user_code: incomplete.user_code }, 200, true);
    const cancelClaim = { enrollment_id: incomplete.enrollment_id, claim_secret: second.claim_secret };
    const { data: abandoned } = await request('enrollments/claim', cancelClaim);
    await authorize(abandoned.access_key, 403);
    await request('enrollments/installed', cancelClaim);
    await authorize(abandoned.access_key, 200);
    await request('enrollments/cancel', cancelClaim);
    await request('enrollments/cancel', cancelClaim);
    await request('enrollments/installed', cancelClaim, 403);
    await authorize(abandoned.access_key, 403);

    const third = claimant();
    const { data: retainedEnrollment } = await request('enrollments', { device_name: 'Workstation', claim_digest: third.claim_digest });
    await request('enrollments/approve', { enrollment_id: retainedEnrollment.enrollment_id, user_code: retainedEnrollment.user_code }, 200, true);
    const retainedClaim = { enrollment_id: retainedEnrollment.enrollment_id, claim_secret: third.claim_secret };
    const { data: retained } = await request('enrollments/claim', retainedClaim);
    await authorize(retained.access_key, 403);
    await request('enrollments/installed', retainedClaim);

    const { data: manual } = await request('credentials', { name: 'Automation' }, 201, true);
    assert.equal(manual.role, 'service');
    assert.equal(manual.configuration.access_key, manual.access_key);

    await mf.setOptions(options('rotated-local-access-password'));
    consoleWorker = await mf.getWorker('console');
    await request('session', undefined, 401, true);
    await request('login', { password }, 401, false, { Origin: origin });
    const rotated = await request('login', { password: 'rotated-local-access-password' }, 200, false, { Origin: origin });
    cookie = rotated.response.headers.get('Set-Cookie').split(';')[0];
    const { data: list } = await request('credentials', undefined, 200, true);
    assert.deepEqual(
      new Set(list.credentials.map(item => item.credential_id)),
      new Set([retained.credential_id, manual.credential.credential_id]),
    );
    assert(list.credentials.every(item => item.revoked_at === null));
    assert.deepEqual(list.usage, { issued: 2, account_bound: 0 });
    assert.equal(list.credentials.find(item => item.credential_id === retained.credential_id).source, 'owner_device');
    assert.equal(list.credentials.find(item => item.credential_id === manual.credential.credential_id).source, 'service_key');
    const { data: history } = await request('credentials/revoked', undefined, 200, true);
    assert.equal(history.next_cursor, null);
    const [revoked] = history.credentials;
    assert.equal(revoked.credential_id, credential.credential_id);
    assert.equal(revoked.source, 'owner_device');
    assert(Number.isSafeInteger(revoked.revoked_at));
    const { data: after } = await request(
      `credentials/revoked?after=${revoked.revoked_at}.${revoked.credential_id}`, undefined, 200, true);
    assert.deepEqual(after, { credentials: [], next_cursor: null });
    await request('credentials/revoked?after=invalid', undefined, 400, true);
    const newAuthority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
    const preserved = await newAuthority.fetch('https://internal/internal/authorize', {
      method: 'POST', body: JSON.stringify({ digest: digest(manual.access_key), share_id: encode(randomBytes(12)), epoch: '1', generation: 1, operation_id: 'after-rotation' }),
    });
    assert.equal(preserved.status, 200);
    await request('enrollments/installed', retainedClaim);
    await request('enrollments/installed', claim, 403);
  } finally {
    await mf.dispose();
  }
});

test('credential history pages across timestamp ties without loading revoked rows as active', async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const login = await consoleWorker.fetch(origin + '/api/login', {
    method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin },
    body: JSON.stringify({ password }),
  });
  assert.equal(login.status, 200);
  const cookie = login.headers.get('Set-Cookie').split(';')[0];
  const get = async path => {
    const response = await consoleWorker.fetch(origin + path, { headers: { Cookie: cookie } });
    assert.equal(response.status, 200, await response.clone().text());
    return response.json();
  };
  const entries = Array.from({ length: 52 }, (_, offset) => {
    const bytes = Buffer.alloc(16, offset);
    return {
      key: 'credential:' + encode(bytes),
      value: { id: [...bytes], principal: [...bytes], name: 'Revoked', source: 'service_key', digest: Array(32).fill(0),
        created_at: 1, last_used_at: null, state: { Revoked: { at: offset === 0 ? 2 : 3 } } },
    };
  });
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const seeded = await authority.fetch('https://internal/__test/access-entries', {
    method: 'POST', body: JSON.stringify(entries),
  });
  assert.equal(seeded.status, 200);
  assert.deepEqual((await get('/api/credentials')).credentials, []);
  const first = await get('/api/credentials/revoked');
  assert.equal(first.credentials.length, 50);
  assert(first.credentials.every(entry => entry.revoked_at === 3));
  assert(first.next_cursor);
  const second = await get('/api/credentials/revoked?after=' + encodeURIComponent(first.next_cursor));
  assert.equal(second.next_cursor, null);
  assert.deepEqual(second.credentials.map(entry => entry.revoked_at), [3, 2]);
  const seen = [...first.credentials, ...second.credentials].map(entry => 'credential:' + entry.credential_id);
  assert.deepEqual(new Set(seen), new Set(entries.map(entry => entry.key)));
});

test('pending enrollments remain discoverable past 1001 installed receipts', async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const login = await consoleWorker.fetch(origin + '/api/login', {
    method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin },
    body: JSON.stringify({ password }),
  });
  assert.equal(login.status, 200);
  const cookie = login.headers.get('Set-Cookie').split(';')[0];
  // '!' sorts strictly before every URL-safe base64 character so these durable
  // receipts would fill the entire prefix window if SQL did not filter first.
  const installedReceipts = Array.from({ length: 1050 }, (_, index) => {
    const id = Buffer.alloc(16);
    id.writeUInt32BE(index, 12);
    return {
      key: 'enrollment:!' + String(index).padStart(4, '0'),
      value: {
        id: [...id], user_code: 'AAAA-AAAA', device_name: 'Old device',
        claim_digest: Array(32).fill(0), created_at: 1, expires_at: 2, next_poll_at: 1,
        state: { Installed: { credential: [...id] } },
      },
    };
  });
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const seeded = await authority.fetch('https://internal/__test/access-entries', {
    method: 'POST', body: JSON.stringify(installedReceipts),
  });
  assert.equal(seeded.status, 200);
  const expired = { ...installedReceipts[0], key: 'enrollment:expired', expires: 2,
    value: { ...installedReceipts[0].value, state: { Pending: { last_approval_limit: null } } } };
  await authority.fetch('https://internal/__test/access-entries', {
    method: 'POST', body: JSON.stringify([expired]),
  });
  const fresh = claimant();
  const created = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ device_name: 'Fresh device', claim_digest: fresh.claim_digest }),
  });
  assert.equal(created.status, 200, await created.clone().text());
  const enrollment = await created.json();
  const listed = await consoleWorker.fetch(origin + '/api/enrollments', { headers: { Cookie: cookie } });
  assert.equal(listed.status, 200, await listed.clone().text());
  const { enrollments } = await listed.json();
  assert.equal(enrollments.length, 1);
  assert.equal(enrollments[0].enrollment_id, enrollment.enrollment_id);
  assert.equal(enrollments[0].user_code, enrollment.user_code);
  const expiredRows = async () => (await (await authority.fetch('https://internal/__test/expired')).json()).count;
  assert.equal(await expiredRows(), 1, 'expired records should stay invisible without deletion on request');
  await authority.fetch('https://internal/__test/alarm');
  assert.equal(await expiredRows(), 0);
  const approved = await consoleWorker.fetch(origin + '/api/enrollments/approve', {
    method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin, Cookie: cookie },
    body: JSON.stringify({ enrollment_id: enrollment.enrollment_id, user_code: enrollment.user_code }),
  });
  assert.equal(approved.status, 200, await approved.clone().text());
  const afterApprove = await consoleWorker.fetch(origin + '/api/enrollments', { headers: { Cookie: cookie } });
  assert.equal(afterApprove.status, 200);
  assert.deepEqual((await afterApprove.json()).enrollments, []);
});

test('production Go protocol clients observe revocation, managed TURN contract and durable administrative termination', { timeout: GO_CLIENT_TEST_TIMEOUT_MS }, async t => {
  const client = await buildGoClient();
  t.after(client.cleanup);
  let upstream = 0;
  const provider = async request => {
    assert.equal(request.url, 'https://rtc.live.cloudflare.com/v1/turn/keys/fixture/credentials/generate-ice-servers');
    assert.equal(request.headers.get('authorization'), 'Bearer test-token');
    assert.deepEqual(await request.json(), { ttl: 1800 });
    upstream++;
    return Response.json({
      iceServers: [
        { urls: 'stun:localhost' },
        { urls: ['turn:127.0.0.1:3478?transport=udp'], username: 'ephemeral-user', credential: 'ephemeral-pass' },
      ],
    }, { status: 201 });
  };
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', false, provider));
  t.after(() => mf.dispose());
  const address = await mf.ready;
  const relayOrigin = address.origin;
  const consoleAddress = new URL(relayOrigin);
  consoleAddress.hostname = 'localhost';
  await mf.setOptions({ ...options(password, consoleAddress.origin, relayOrigin, false, provider), port: Number(address.port) });
  const { stdout } = await execFileAsync(client.binary, [
    '-endpoint', relayOrigin + '/v2/ws', '-access-console', consoleAddress.origin,
  ], {
    cwd: repositoryRoot, timeout: GO_CLIENT_RUN_TIMEOUT_MS, windowsHide: true,
    env: { ...process.env, WINDSHARE_OWNER_PASSWORD: password }, maxBuffer: GO_CLIENT_MAX_BUFFER_BYTES,
  });
  assert.match(stdout, /PASS:/);
  assert.equal(upstream, 1, 'only the active fallback escalation may mint upstream TURN credentials');
});

async function registrationFixture() {
  const vectors = JSON.parse(await readFile(join(repositoryRoot, 'core/testvectors/v2-session.json'), 'utf8'));
  const registration = vectors.cases.find(v => v.name === 'relay-capacity-registration');
  const init = Buffer.from(registration.registerInitB64, 'base64');
  const headerBytes = 8, shareBytes = 12;
  const share = encode(init.subarray(headerBytes, headerBytes + shareBytes));
  return { share, shareBytes, init };
}

test('a malformed sender key keeps the protocol refusal without opening share storage or calling Access', { timeout: 10_000 }, async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const { share, init } = await registrationFixture();
  const { ACCESS, SHARES } = await mf.getBindings('relay');
  const response = await mf.dispatchFetch('https://127.0.0.1/v2/ws?share_id=' + share, {
    headers: { Upgrade: 'websocket', Authorization: 'Bearer invalid' },
  });
  assert.equal(response.status, 101);
  const ws = response.webSocket;
  ws.accept();
  const reply = new Promise(resolve => ws.addEventListener('message', resolve, { once: true }));
  ws.send(init);
  const frame = Buffer.from((await reply).data);
  const accessDenied = 13;
  assert.equal(frame.toString('ascii', 0, 4), 'WS2E');
  assert.equal(frame.readUInt16BE(6), accessDenied);
  ws.close();
  const audit = await SHARES.getByName(share).fetch('https://internal/__test/share-storage');
  assert.equal((await audit.json()).initialized, false);
  const calls = await ACCESS.getByName('authority').fetch('https://internal/__test/fetches');
  assert.equal((await calls.json()).fetches, 0);
});

async function pendingRegistration(t) {
  const configuration = options(password, origin, 'https://127.0.0.1', true);
  const mf = new Miniflare(configuration);
  t.after(() => mf.dispose());
  let authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const get = async name => (await authority.fetch('https://internal/__test/' + name)).json();
  const post = (path, body, cookie = '') => authority.fetch(origin + path, {
    method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin, Cookie: cookie },
    body: JSON.stringify(body),
  });
  const login = await post('/api/login', { password });
  const cookie = login.headers.get('Set-Cookie').split(';')[0];
  const created = await (await post('/api/credentials', { name: 'share lifecycle' }, cookie)).json();
  const credential = created.credential.credential_id;
  const { share, shareBytes, init } = await registrationFixture();
  const response = await mf.dispatchFetch('https://127.0.0.1/v2/ws?share_id=' + share, {
    headers: { Upgrade: 'websocket', Authorization: 'Bearer ' + created.access_key },
  });
  assert.equal(response.status, 101);
  const ws = response.webSocket;
  ws.accept();
  const challenge = new Promise(resolve => ws.addEventListener('message', resolve, { once: true }));
  ws.send(init);
  await challenge;
  assert.deepEqual(await get('registrations'), [{ credential, share, generation: 1 }]);
  const restart = async () => {
    await mf.setOptions(configuration);
    authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  };
  return { mf, restart, get, post, cookie, created, credential, share, shareBytes, init, ws,
    get authority() { return authority; } };
}

test('relay acknowledges a peer close before share registration', { timeout: 10_000 }, async t => {
  const mf = new Miniflare(options());
  t.after(() => mf.dispose());
  const share = encode(randomBytes(12));
  const response = await mf.dispatchFetch('https://127.0.0.1/v2/ws?share_id=' + share, {
    headers: { Upgrade: 'websocket' },
  });
  assert.equal(response.status, 101);
  const ws = response.webSocket;
  ws.accept();
  const closed = new Promise(resolve => ws.addEventListener('close', resolve, { once: true }));
  ws.close(1000, 'done');
  assert.equal((await closed).code, 1000);
});

test('successful registration retirement schedules only receipt expiry', { timeout: 30_000 }, async t => {
  const { mf, share, credential, get, ws } = await pendingRegistration(t);
  const target = (await mf.getBindings('relay')).SHARES.getByName(share);
  const retention = 24 * 60 * 60 * 1000;
  const started = Date.now();
  const stopped = await target.fetch('https://internal/internal/terminate', {
    method: 'POST', body: JSON.stringify({ credential_id: credential }),
  });
  assert.equal(stopped.status, 200);
  ws.close();
  for (let i = 0; i < 100 && (await get('registrations')).length; i++) await delay(20);
  assert.deepEqual(await get('registrations'), []);
  const { alarm } = await (await target.fetch('https://internal/__test/share-storage')).json();
  assert.ok(alarm >= started + retention && alarm <= Date.now() + retention, 'unexpected retirement wake at ' + alarm);
});

test('abandoned registration retries cleanup after restart and stale cleanup cannot erase a new grant', { timeout: 30_000 }, async t => {
  const fixture = await pendingRegistration(t);
  const { mf, get, post, cookie, created, credential, share, shareBytes, init, ws } = fixture;
  await fixture.authority.fetch('https://internal/__test/hold-retirement');
  ws.close();
  let held;
  for (let i = 0; i < 100 && !held; i++) {
    held = await get('held');
    if (!held) await delay(20);
  }
  assert.ok(held, 'closing an unfinished handshake did not schedule retirement');
  assert.equal((await get('registrations')).length, 1, 'failed cleanup lost the index entry');

  await fixture.restart();
  const { authority } = fixture;
  const target = (await mf.getBindings('relay')).SHARES.getByName(share);
  assert.equal((await target.fetch('https://internal/__test/alarm')).status, 200);
  assert.deepEqual(await get('registrations'), []);
  const storage = async () => (await target.fetch('https://internal/__test/share-storage')).json();
  assert.deepEqual(await storage(), { initialized: false, alarm: null, fences: 0 });

  // Recreating the same share restarts its counter. Replaying a delayed
  // retirement from the previous object must leave the new grant intact.
  const reopened = await mf.dispatchFetch('https://127.0.0.1/v2/ws?share_id=' + share, {
    headers: { Upgrade: 'websocket', Authorization: 'Bearer ' + created.access_key },
  });
  const next = reopened.webSocket;
  next.accept();
  assert.equal((await storage()).initialized, false);
  const nextChallenge = new Promise(resolve => next.addEventListener('message', resolve, { once: true }));
  next.send(init);
  await nextChallenge;
  assert.equal((await storage()).initialized, true);
  assert.equal((await post('/internal/retire', held)).status, 200);
  assert.deepEqual(await get('registrations'), [{ credential, share, generation: 1 }]);
  next.close();
  for (let i = 0; i < 100 && (await get('registrations')).length; i++) await delay(20);
  assert.deepEqual(await get('registrations'), []);

  const grant = (share_id, generation) => post('/internal/authorize', {
    digest: digest(created.access_key), share_id, epoch: held.epoch, generation, operation_id: 'retry',
  });
  assert.equal((await grant(share, 2)).status, 200);
  assert.equal((await grant(share, 1)).status, 200);
  assert.equal((await post('/internal/retire', held)).status, 200);
  assert.deepEqual(await get('registrations'), [{ credential, share, generation: 2 }]);
  // A full batch of historical IDs sorts ahead of this share. Their removal
  // must leave the current registration eligible for the very first alarm.
  for (let i = 1; i <= 32; i++) {
    const id = Buffer.alloc(shareBytes);
    id[shareBytes - 1] = i;
    assert.equal((await grant(encode(id), 1)).status, 200);
    assert.equal((await post('/internal/retire', { ...held, share_id: [...id] })).status, 200);
  }
  const revoked = await post('/api/credentials/revoke', { credential_id: credential, terminate_shares: true }, cookie);
  assert.equal(revoked.status, 200);
  assert.deepEqual((await get('queue')).map(row => row.share), [share]);
  assert.equal((await post('/internal/retire', {
    share_id: held.share_id, epoch: held.epoch, retirement: { through: 2, retain: null },
  })).status, 200);
  assert.deepEqual(await get('registrations'), []);
  assert.deepEqual((await get('queue')).map(row => row.share), [share], 'cleanup dropped an already queued stop');
  assert.equal((await authority.fetch('https://internal/__test/alarm')).status, 200);
  assert.deepEqual(await get('queue'), []);
});

test('failed termination batches preserve retry responsibility without starving later targets', { timeout: 30_000 }, async () => {
  const configuration = options(password, origin, 'https://127.0.0.1', true);
  const mf = new Miniflare(configuration);
  try {
    const bindings = await mf.getBindings('relay');
    let authority = bindings.ACCESS.getByName('authority');
    const post = (path, body, cookie = '') => authority.fetch(origin + path, {
      method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin, Cookie: cookie },
      body: JSON.stringify(body),
    });
    const login = await post('/api/login', { password });
    assert.equal(login.status, 200);
    const cookie = login.headers.get('Set-Cookie').split(';')[0];
    const created = await post('/api/credentials', { name: 'queue regression' }, cookie);
    assert.equal(created.status, 201);
    const credential = await created.json();
    const shares = Array.from({ length: 32 }, (_, index) => {
      const bytes = Buffer.alloc(12); bytes[11] = index + 1; return encode(bytes);
    });
    const healthy = encode(Buffer.alloc(12, 255));
    for (const share of shares) {
      const response = await bindings.SHARES.getByName(share).fetch('https://internal/__test/fail-termination', { method: 'POST' });
      assert.equal(response.status, 200);
    }
    for (const share of [...shares, healthy]) {
      const response = await post('/internal/authorize', {
        digest: digest(credential.access_key), share_id: share, epoch: '1', generation: 1, operation_id: 'queue-regression',
      });
      assert.equal(response.status, 200);
    }
    const revoked = await post('/api/credentials/revoke', {
      credential_id: credential.credential.credential_id, terminate_shares: true,
    }, cookie);
    assert.equal(revoked.status, 200);
    const queue = async () => (await authority.fetch('https://internal/__test/queue')).json();
    assert.equal((await authority.fetch('https://internal/__test/alarm')).status, 200);
    let remaining = await queue();
    assert.equal(remaining.length, 33);
    assert.equal(remaining.find(row => row.share === healthy).next_attempt, 0);
    assert.ok(remaining.filter(row => row.share !== healthy).every(row => row.next_attempt > 0));
    await mf.setOptions(configuration);
    authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
    assert.equal((await authority.fetch('https://internal/__test/alarm')).status, 200);
    remaining = await queue();
    assert.equal(remaining.length, 32);
    assert.ok(remaining.every(row => row.share !== healthy), 'failed targets blocked a later termination after restart');
    const stopped = await (await mf.getBindings('relay')).SHARES.getByName(healthy).fetch('https://internal/internal/terminate', {
      method: 'POST', body: JSON.stringify({ credential_id: credential.credential.credential_id }),
    });
    assert.equal(stopped.status, 200, 'terminating an empty target must be idempotent');
    const fenced = (await mf.getBindings('relay')).SHARES.getByName(healthy);
    assert.equal((await fenced.fetch('https://internal/__test/alarm')).status, 200);
    assert.equal((await (await fenced.fetch('https://internal/__test/share-storage')).json()).fences, 1,
      'collection must preserve an administrative revocation on an otherwise empty target');
  } finally { await mf.dispose(); }
});

test('managed TURN reserves durable attempts across devices and pauses only new grants', { timeout: 30_000 }, async t => {
  const relayOrigin = 'https://127.0.0.1';
  const urls = ['turn:localhost:3478', 'turns:localhost:443?transport=tcp'];
  const grant = { urls, username: 'guest', password: 'ephemeral', ttl_seconds: 1800 };
  const iceServers = [
    { urls: 'stun:localhost' },
    { urls: urls[0], username: grant.username, credential: grant.password },
    { urls: 'turn:other.example', username: grant.username, credential: 'other' },
    { urls: [...urls, 'turn:bad@example.org'], username: grant.username, credential: grant.password },
  ];
  let upstream = 0;
  const configuration = options(password, origin, relayOrigin, true, async request => {
    assert.equal(request.url, 'https://rtc.live.cloudflare.com/v1/turn/keys/fixture/credentials/generate-ice-servers');
    assert.equal(request.headers.get('authorization'), 'Bearer test-token');
    assert.deepEqual(await request.json(), { ttl: 1800 });
    upstream++;
    if (upstream <= 2) {
      const limit = 32 * 1024;
      const size = upstream === 1 ? limit + 1 : limit;
      const bytes = new TextEncoder().encode(JSON.stringify({ iceServers }).padEnd(size));
      return new Response(new ReadableStream({
        start(controller) {
          controller.enqueue(bytes.subarray(0, limit / 2));
          controller.enqueue(bytes.subarray(limit / 2));
          controller.close();
        },
      }), { status: 201 });
    }
    return Response.json({ iceServers }, { status: 201 });
  });
  const mf = new Miniflare(configuration);
  t.after(() => mf.dispose());
  let edge = await mf.getWorker('relay');
  let ui = await mf.getWorker('console');
  let cookie = '';
  const admin = (path, body) => ui.fetch(origin + '/api/' + path, {
    method: body ? 'POST' : 'GET',
    headers: { Origin: origin, Cookie: cookie, 'Content-Type': 'application/json' },
    ...(body ? { body: JSON.stringify(body) } : {}),
  });
  const issue = key => edge.fetch(relayOrigin + '/v2/turn/credentials', {
    method: 'POST', headers: { Authorization: 'Bearer ' + key },
  });
  const refusal = async (key, status, error) => {
    const response = await issue(key);
    assert.equal(response.status, status);
    assert.deepEqual(await response.json(), { error });
  };
  const discovery = async () => (await (await edge.fetch(relayOrigin + '/.well-known/windshare')).json()).managed_turn;
  let authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const changes = async () => (await authority.fetch('https://internal/__test/changes')).json();
  const status = async () => (await admin('turn/status')).json();
  const limits = { hourly: 21, daily: 22 };
  assert.equal((await admin('turn/limits', limits)).status, 401);
  assert.equal(await discovery(), true);
  const empty = await changes();
  await refusal('invalid', 403, 'access_denied');
  assert.deepEqual(await changes(), empty);

  const login = await admin('login', { password });
  assert.equal(login.status, 200);
  cookie = login.headers.get('set-cookie').split(';')[0];
  assert.equal((await (await admin('session')).json()).capabilities.managed_turn, true);
  const created = await (await admin('credentials', { name: 'local TURN test' })).json();
  const key = created.configuration.access_key;
  assert.equal((await admin('turn/toggle', { enabled: false })).status, 200);
  const paused = await changes();
  await refusal(key, 403, 'turn_disabled');
  await refusal('invalid', 403, 'access_denied');
  assert.equal(await discovery(), true);
  assert.deepEqual(await changes(), paused);
  assert.equal(upstream, 0);

  assert.equal((await admin('turn/toggle', { enabled: true })).status, 200);
  for (const invalid of [{}, { daily: null }, { monthly: 1 }, { hourly: 0, daily: 1 }, { hourly: 1, daily: -1 }, { hourly: 0.5, daily: 1 }]) {
    assert.equal((await admin('turn/limits', invalid)).status, 400);
  }
  assert.equal((await admin('turn/limits', limits)).status, 200);
  await refusal(key, 503, 'turn_unavailable');
  for (let i = 1; i < 20; i++) {
    const response = await issue(key);
    assert.equal(response.status, 200);
    assert.equal(response.headers.get('cache-control'), 'no-store');
    assert.deepEqual(await response.json(), grant);
  }
  // Recreate the Worker and both object instances with the same SQLite storage.
  await mf.setOptions(configuration);
  edge = await mf.getWorker('relay');
  ui = await mf.getWorker('console');
  authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  assert.deepEqual(await status(), { enabled: true, limits, device_per_minute: 20, used: { hourly: 20, daily: 20 } });
  const before = await changes();
  const limited = await issue(key);
  assert.equal(limited.status, 429);
  const delay = (await limited.json()).retry_after_ms;
  assert.equal(delay, 60_000);
  assert.equal(Number(limited.headers.get('retry-after')), Math.ceil(delay / 1000));
  assert.deepEqual(await changes(), before);
  assert.equal(upstream, 20);

  const other = (await (await admin('credentials', { name: 'second device' })).json()).configuration.access_key;
  const responses = await Promise.all([issue(other), issue(other)]);
  assert.deepEqual(responses.map(r => r.status).sort(), [200, 429]);
  const hourly = responses.find(r => r.status === 429);
  assert.equal(hourly.headers.get('retry-after'), '60');
  assert.equal((await hourly.json()).retry_after_ms, 60_000);
  assert.equal(upstream, 21);
  assert.equal((await admin('turn/toggle', { enabled: false })).status, 200);
  assert.equal((await admin('turn/toggle', { enabled: true })).status, 200);
  assert.equal((await issue(other)).status, 429);
  assert.equal((await admin('turn/limits', { daily: 21 })).status, 200);
  const updated = await (await admin('turn/limits', { hourly: 23 })).json();
  assert.deepEqual(updated.limits, { hourly: 23, daily: 21 });
  assert.deepEqual(updated.used, { hourly: 21, daily: 21 });
  assert.equal((await issue(other)).status, 429);
  assert.equal((await admin('turn/limits', { daily: 22 })).status, 200);
  assert.equal((await issue(other)).status, 200);
  const daily = await issue(other);
  assert.equal(daily.status, 429);
  assert.equal(daily.headers.get('retry-after'), '60');
  assert.equal((await daily.json()).retry_after_ms, 60_000);
  assert.deepEqual((await status()).used, { hourly: 22, daily: 22 });
  assert.equal(upstream, 22);

  assert.equal((await admin('credentials/revoke', { credential_id: created.credential.credential_id, terminate_shares: false })).status, 200);
  await refusal(key, 403, 'access_denied');
  assert.equal((await admin('turn/toggle', { enabled: false })).status, 200);
  await refusal(key, 403, 'access_denied');
});

test('AccessObject provisions partial indexes once per instance and runs zero DDL on online requests', { timeout: 30_000 }, async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const audit = async () => (await authority.fetch('https://internal/__test/schema-audit')).json();
  const expectedIndexes = [
    'access_active_credentials',
    'access_entry_expiry',
    'access_pending_approvals',
    'access_revoked_credentials',
  ];

  assert.deepEqual(await audit(), { indexes: [], ddlCount: 0 });
  const uninitializedTurn = await authority.fetch('https://internal/internal/authorize-turn', {
    method: 'POST', body: JSON.stringify({ digest: digest('unknown') }),
  });
  assert.equal(uninitializedTurn.status, 403);
  assert.deepEqual(await audit(), { indexes: [], ddlCount: 0 });

  const login = await consoleWorker.fetch(origin + '/api/login', {
    method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin },
    body: JSON.stringify({ password }),
  });
  assert.equal(login.status, 200);
  const cookie = login.headers.get('Set-Cookie').split(';')[0];
  const initialSchema = await audit();
  assert.deepEqual(initialSchema.indexes, expectedIndexes);
  assert.ok(initialSchema.ddlCount > 0);

  const admin = (path, body) => consoleWorker.fetch(origin + '/api/' + path, {
    method: body === undefined ? 'GET' : 'POST',
    headers: { Cookie: cookie, ...(body === undefined ? {} : { 'Content-Type': 'application/json', Origin: origin }) },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  assert.equal((await admin('credentials')).status, 200);
  assert.equal((await admin('credentials/revoked')).status, 200);
  assert.equal((await admin('enrollments')).status, 200);
  const createdRes = await admin('credentials', { name: 'schema-audit-key' });
  assert.equal(createdRes.status, 201);
  const created = await createdRes.json();
  const authorized = await authority.fetch('https://internal/internal/authorize', {
    method: 'POST',
    body: JSON.stringify({
      digest: digest(created.access_key),
      share_id: encode(randomBytes(12)),
      epoch: '1', generation: 1, operation_id: 'schema-audit',
    }),
  });
  assert.equal(authorized.status, 200);
  const turnAuthorized = await authority.fetch('https://internal/internal/authorize-turn', {
    method: 'POST', body: JSON.stringify({ digest: digest(created.access_key) }),
  });
  assert.equal(turnAuthorized.status, 200);
  assert.equal((await admin('credentials/revoke', {
    credential_id: created.credential.credential_id,
    terminate_shares: false,
  })).status, 200);
  assert.equal((await admin('credentials/revoked')).status, 200);
  assert.equal((await authority.fetch('https://internal/__test/alarm')).status, 200);

  assert.deepEqual(await audit(), initialSchema);
});

test('AccessObject bounds streamed POST bodies without Content-Length and preserves empty-body validation', { timeout: 30_000 }, async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const audit = async () => (await authority.fetch('https://internal/__test/schema-audit')).json();
  const limit = 4096;

  // Empty POST without a body must remain 400 invalid_json (not 503) and skip schema DDL.
  const empty = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
  });
  assert.equal(empty.status, 400);
  assert.deepEqual(await empty.json(), { error: 'invalid_json' });
  assert.equal((await audit()).ddlCount, 0);

  // Oversized chunked stream without Content-Length that stalls open after crossing
  // MAX_BODY_BYTES must reject 413 immediately instead of buffering until EOF.
  let emitted = 0;
  let releaseStall;
  const stalled = new Promise(resolve => { releaseStall = resolve; });
  t.after(() => releaseStall());
  const multiChunk = new ReadableStream({
    pull(controller) {
      if (emitted < 5) {
        emitted += 1;
        controller.enqueue(new Uint8Array(1024).fill(0x20));
        return;
      }
      return stalled;
    },
    cancel() { releaseStall(); },
  });
  const oversized = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: multiChunk, duplex: 'half',
  });
  assert.equal(oversized.status, 413);
  assert.deepEqual(await oversized.json(), { error: 'body_too_large' });
  assert.equal((await audit()).ddlCount, 0);

  // A single chunk larger than MAX_BODY_BYTES without Content-Length must also reject 413.
  const singleOversized = new ReadableStream({
    start(controller) {
      controller.enqueue(new Uint8Array(64 * 1024).fill(0x20));
      controller.close();
    },
  });
  const singleRes = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: singleOversized, duplex: 'half',
  });
  assert.equal(singleRes.status, 413);
  assert.deepEqual(await singleRes.json(), { error: 'body_too_large' });

  // Streamed POST at the exact 4096-byte boundary without Content-Length must still succeed.
  const device = claimant();
  const exactBytes = new TextEncoder().encode(
    JSON.stringify({ device_name: 'Streamed', claim_digest: device.claim_digest }).padEnd(limit),
  );
  assert.equal(exactBytes.length, limit);
  const exactStream = new ReadableStream({
    start(controller) {
      controller.enqueue(exactBytes.subarray(0, 2048));
      controller.enqueue(exactBytes.subarray(2048));
      controller.close();
    },
  });
  const ok = await consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: exactStream, duplex: 'half',
  });
  assert.equal(ok.status, 200, await ok.clone().text());
  const enrollment = await ok.json();
  assert.ok(enrollment.enrollment_id);
});

test('AccessObject login and enrollment rate limits return remaining window time', { timeout: 30_000 }, async t => {
  const mf = new Miniflare(options(password, origin, 'https://127.0.0.1', true));
  t.after(() => mf.dispose());
  const consoleWorker = await mf.getWorker('console');
  const authority = (await mf.getBindings('relay')).ACCESS.getByName('authority');
  const setNow = async now => {
    const res = await authority.fetch('https://internal/__test/now', {
      method: 'POST', body: JSON.stringify({ now }),
    });
    assert.equal(res.status, 200);
  };
  const windowMs = 15 * 60 * 1_000;
  const t0 = Date.UTC(2035, 0, 1, 12, 0);
  await setNow(t0);

  const login = (ip, supplied) => consoleWorker.fetch(origin + '/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Origin: origin, 'CF-Connecting-IP': ip },
    body: JSON.stringify({ password: supplied }),
  });
  for (let i = 0; i < 8; i++) {
    assert.equal((await login('192.0.2.41', 'wrong')).status, 401);
  }
  await setNow(t0 + 60_000);
  const loginFirst = await login('192.0.2.41', 'wrong');
  assert.equal(loginFirst.status, 429);
  assert.deepEqual(await loginFirst.json(), { error: 'slow_down', retry_after_ms: windowMs - 60_000 });

  await setNow(t0 + windowMs - 20_000);
  const loginSecond = await login('192.0.2.41', 'wrong');
  assert.equal(loginSecond.status, 429);
  assert.deepEqual(await loginSecond.json(), { error: 'slow_down', retry_after_ms: 20_000 });

  // Another source remains unaffected while the first source is throttled.
  assert.equal((await login('192.0.2.42', password)).status, 200);
  await setNow(t0 + windowMs);
  assert.equal((await login('192.0.2.41', password)).status, 200);

  const enrollStart = t0 + windowMs;
  const enroll = ip => consoleWorker.fetch(origin + '/api/enrollments', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': ip },
    body: JSON.stringify({ device_name: 'Device', claim_digest: claimant().claim_digest }),
  });
  for (let i = 0; i < 30; i++) {
    assert.equal((await enroll('192.0.2.43')).status, 200);
  }
  await setNow(enrollStart + 5 * 60_000);
  const enrollLimited = await enroll('192.0.2.43');
  assert.equal(enrollLimited.status, 429);
  assert.deepEqual(await enrollLimited.json(), { error: 'slow_down', retry_after_ms: windowMs - 5 * 60_000 });

  await setNow(enrollStart + windowMs);
  assert.equal((await enroll('192.0.2.43')).status, 200);
});
