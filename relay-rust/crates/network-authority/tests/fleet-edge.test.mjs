import assert from 'node:assert/strict';
import { createHash, createPublicKey, generateKeyPairSync, randomBytes, sign } from 'node:crypto';
import test from 'node:test';
import { derivePasswordVerifier, fixture, signedDescriptor } from './local-worker.mjs';

const MAX_DESCRIPTOR_BYTES = 16 * 1024;
const MAX_DNS_BYTES = 16 * 1024;
const MAX_DIRECTORY_BYTES = 512 * 1024;
const KV_DIRECTORY_KEY = 'windshare-network';

function directoryDigest(envelope) {
  return createHash('sha256').update(Buffer.from(envelope.payload, 'base64url')).digest('base64url');
}

function makeEd25519Identity() {
  const privateKey = generateKeyPairSync('ed25519').privateKey;
  const rawPublic = createPublicKey(privateKey).export({ type: 'spki', format: 'der' }).subarray(-32);
  return { privateKey, rawPublic, publicKey: rawPublic.toString('base64url') };
}

const OPERATOR_VERIFIER = derivePasswordVerifier('admin', 'operator', 'Operator-Password-2026!');

async function initAdmin(worker) {
  const response = await worker.fetch('https://localhost/v1/admin/initialize', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Origin: 'https://localhost' },
    body: JSON.stringify({
      username: 'operator',
      password_verifier: OPERATOR_VERIFIER,
      token: 'local-initialization-token',
    }),
  });
  const body = await response.json();
  assert.equal(response.status, 200, JSON.stringify(body));
  return {
    cookie: response.headers.get('set-cookie').split(';')[0],
    csrf: body.csrf,
  };
}

const analyticsSecrets = { ANALYTICS_ACCOUNT_ID: 'account', ANALYTICS_READ_TOKEN: 'analytics-test' };

test('a deployment without analytics ignores retained Worker secrets', async t => {
  let queries = 0;
  const { worker } = await fixture(t, { ...analyticsSecrets, ANALYTICS_ENABLED: 'false' }, {
    outbound: async (_request, url) => {
      if (url.href === 'https://api.cloudflare.com/client/v4/graphql') queries++;
    },
  });
  const admin = await initAdmin(worker);
  const response = await worker.fetch('https://localhost/v1/admin/quota', { headers: { Cookie: admin.cookie } });
  assert.deepEqual(await response.json(), { status: 'unconfigured' });
  assert.equal(queries, 0);
});

test('only authenticated admins can request cached daily DO usage', async t => {
  const extra = { ...analyticsSecrets, ANALYTICS_ENABLED: 'true' };
  let queries = 0;
  const { worker } = await fixture(t, extra, {
    outbound: async (request, url) => {
      if (url.href !== 'https://api.cloudflare.com/client/v4/graphql') return;
      queries++;
      assert.equal(request.method, 'POST');
      const { variables } = await request.json();
      assert.equal(variables.account, extra.ANALYTICS_ACCOUNT_ID);
      assert.match(variables.date, /^\d{4}-\d\d-\d\d$/);
      if (queries === 1) return Response.json({ errors: [{ message: 'sensitive upstream detail' }] });
      return Response.json({ data: { viewer: { accounts: [{
        durableObjectsPeriodicGroups: [{ sum: { duration: 3.5, rowsRead: 27, rowsWritten: 19 } }],
        durableObjectsInvocationsAdaptiveGroups: [{ sum: { requests: 4 } }],
      }] } } });
    },
  });
  const admin = await initAdmin(worker);
  const read = cookie => worker.fetch('https://localhost/v1/admin/quota', { headers: { Cookie: cookie } });
  const failed = await read(admin.cookie);
  assert.equal(failed.status, 503);
  assert.doesNotMatch(await failed.text(), /sensitive/);
  const response = await read(admin.cookie);
  assert.equal(response.status, 200);
  const usage = await response.json();
  assert.ok(usage.sampled_at > 0);
  assert.deepEqual(usage, { status: 'available', sampled_at: usage.sampled_at, invocations: 4, duration: 3.5, reads: 27, writes: 19 });
  assert.equal((await read('')).status, 403);
  assert.deepEqual(await (await read(admin.cookie)).json(), usage);
  assert.equal(queries, 2);
});

test('discover_node enforces SSRF, DNS, redirect, size, and role/identity guards at the Worker edge', async t => {
  let customOutbound = null;
  const { worker, requests, enrollment, authority, release } = await fixture(
    t,
    {
      API_ORIGIN: 'https://api.example',
      AUTHORITY_ORIGIN: 'https://origin.example',
    },
    {
      outbound: async (request, url) => (customOutbound ? customOutbound(request, url) : undefined),
    },
  );
  const admin = await initAdmin(worker);

  async function adminPost(path, body, status = 200, headers = {}) {
    const response = await worker.fetch('https://localhost' + path, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Origin: 'https://localhost',
        Cookie: admin.cookie,
        'X-CSRF-Token': admin.csrf,
        ...headers,
      },
      body: JSON.stringify(body),
    });
    const value = await response.json();
    assert.equal(response.status, status, JSON.stringify(value));
    return value;
  }

  // Edge-prepared admin routes must fail CSRF in the DO before any outbound DNS or HTTP fetch.
  for (const [path, body] of [
    ['/v1/admin/nodes/discover', { url: enrollment.url }],
    ['/v1/admin/nodes', enrollment],
  ]) {
    const rejected = await adminPost(path, body, 403, { 'X-CSRF-Token': 'wrong' });
    assert.equal(rejected.reason, 'csrf', path);
    assert.equal(requests.length, 0, `${path} invalid CSRF must not trigger outbound fetch`);
  }

  // Reserved frontend/control origins and non-canonical URLs fail before any outbound DNS or HTTP request.
  for (const [blockedURL, reason] of [
    [release.link_host, 'reserved_node_host'],
    [release.backup_entry, 'reserved_node_host'],
    ['https://api.example', 'reserved_node_host'],
    ['https://origin.example', 'reserved_node_host'],
    ['https://localhost', 'invalid_node_url'],
    ['https://foo.localhost', 'invalid_node_url'],
    ['https://foo.internal', 'invalid_node_url'],
    ['http://relay.example', 'invalid_node_url'],
    ['https://1.1.1.1', 'invalid_node_url'],
    ['https://relay.example:0', 'invalid_node_url'],
    ['https://relay.example/custom', 'invalid_node_url'],
  ]) {
    const before = requests.length;
    const result = await adminPost('/v1/admin/nodes/discover', { url: blockedURL }, 400);
    assert.equal(result.kind, 'node_discovery', blockedURL);
    assert.equal(result.reason, reason, blockedURL);
    assert.equal(requests.length, before, `expected no outbound fetch for ${blockedURL}`);
  }

  // DoH validation rejects private/loopback IPs, incomplete/error replies, empty answers, and oversized responses
  // before touching the target host's descriptor endpoint.
  const dnsFailureCases = [
    {
      name: 'private IPv4',
      status: 422,
      reason: 'node_non_public_address',
      answer: type => (type === '1' ? [{ type: 1, data: '10.0.0.1' }] : []),
    },
    {
      name: 'loopback IPv4',
      status: 422,
      reason: 'node_non_public_address',
      answer: type => (type === '1' ? [{ type: 1, data: '127.0.0.1' }] : []),
    },
    { name: 'empty A and AAAA', status: 502, reason: 'node_dns_failed', answer: () => [] },
    {
      name: 'truncated DNS reply',
      status: 502,
      reason: 'node_dns_failed',
      reply: { Status: 0, TC: true, Answer: [{ type: 1, data: '1.1.1.1' }] },
    },
    {
      name: 'SERVFAIL DNS reply',
      status: 502,
      reason: 'node_dns_failed',
      reply: { Status: 2, TC: false, Answer: [] },
    },
    {
      name: 'oversized DoH body',
      status: 502,
      reason: 'node_dns_failed',
      raw: () => new Response(' '.repeat(MAX_DNS_BYTES + 1), { headers: { 'Content-Type': 'application/dns-json' } }),
    },
  ];
  for (const scenario of dnsFailureCases) {
    const before = requests.length;
    customOutbound = (_req, url) => {
      assert.equal(url.hostname, 'cloudflare-dns.com', `${scenario.name} must not fetch descriptor`);
      if (scenario.raw) return scenario.raw();
      if (scenario.reply) return Response.json(scenario.reply);
      return Response.json({ Status: 0, TC: false, Answer: scenario.answer(url.searchParams.get('type')) });
    };
    const result = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, scenario.status);
    assert.equal(result.kind, 'node_discovery', scenario.name);
    assert.equal(result.reason, scenario.reason, scenario.name);
    assert.ok(requests.length > before, `${scenario.name} should query DoH`);
    assert.ok(
      requests.slice(before).every(href => new URL(href).hostname === 'cloudflare-dns.com'),
      `${scenario.name} leaked request to target host`,
    );
  }

  // Public IPv6-only DNS succeeds through try_join!(A, AAAA).
  customOutbound = (_req, url) => {
    if (url.hostname === 'cloudflare-dns.com') {
      return Response.json({
        Status: 0,
        TC: false,
        Answer: url.searchParams.get('type') === '28' ? [{ type: 28, data: '2606:4700::1' }] : [],
      });
    }
    return undefined;
  };
  const ipv6Discovery = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url });
  assert.equal(ipv6Discovery.node_key, enrollment.node_key);

  // Redirect responses are refused without following Location.
  const beforeRedirect = requests.length;
  customOutbound = (_req, url) => {
    if (url.hostname === 'relay.example') {
      return new Response(null, { status: 302, headers: { Location: 'https://redirected.example/.well-known/windshare' } });
    }
    return undefined;
  };
  const redirectResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 502);
  assert.equal(redirectResult.kind, 'node_discovery');
  assert.equal(redirectResult.reason, 'node_redirect_refused');
  assert.ok(
    !requests.slice(beforeRedirect).some(href => href.includes('redirected.example')),
    'discover_node must not follow redirects',
  );

  // Transport failures, non-200 HTTP statuses, oversized responses, and descriptor rejections carry distinct reasons.
  customOutbound = (_req, url) => {
    if (url.hostname !== 'relay.example') return undefined;
    let sent = false;
    const body = new ReadableStream({
      pull(controller) {
        if (!sent) {
          sent = true;
          controller.enqueue(new Uint8Array([0x7b]));
          return;
        }
        controller.error(new Error('connection reset'));
      },
    });
    return new Response(body, {
      status: 200,
      headers: { 'Content-Type': 'application/json', 'Content-Length': '100' },
    });
  };
  const unreachableResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 502);
  assert.equal(unreachableResult.kind, 'node_discovery');
  assert.equal(unreachableResult.reason, 'node_unreachable');

  customOutbound = (_req, url) => (url.hostname === 'relay.example' ? new Response('not found', { status: 404 }) : undefined);
  const notFoundResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 502);
  assert.equal(notFoundResult.kind, 'node_discovery');
  assert.equal(notFoundResult.reason, 'node_http_status');
  assert.equal(notFoundResult.status, 404);

  customOutbound = (_req, url) => (url.hostname === 'relay.example' ? new Response('boom', { status: 500 }) : undefined);
  const serverErrorResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 502);
  assert.equal(serverErrorResult.kind, 'node_discovery');
  assert.equal(serverErrorResult.reason, 'node_http_status');
  assert.equal(serverErrorResult.status, 500);

  customOutbound = (_req, url) => {
    if (url.hostname !== 'relay.example') return undefined;
    const chunk = new Uint8Array(4096).fill(0x20);
    const tail = new Uint8Array(1).fill(0x20);
    const body = new ReadableStream({
      start(controller) {
        for (let i = 0; i < MAX_DESCRIPTOR_BYTES / chunk.length; i++) controller.enqueue(chunk);
        controller.enqueue(tail);
        controller.close();
      },
    });
    return new Response(body, { status: 200, headers: { 'Content-Type': 'application/json' } });
  };
  const oversizedResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 422);
  assert.equal(oversizedResult.kind, 'node_discovery');
  assert.equal(oversizedResult.reason, 'node_invalid_descriptor');

  const descriptorIdentity = makeEd25519Identity();
  const expiredAt = Math.floor(Date.now() / 1000) - 60;
  customOutbound = (_req, url) => {
    if (url.hostname !== 'relay.example') return undefined;
    return Response.json(
      signedDescriptor('relay.example', descriptorIdentity.privateKey, descriptorIdentity.rawPublic, authority, {
        issued_at: expiredAt - 300,
        expires_at: expiredAt,
      }),
    );
  };
  const expiredResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 422);
  assert.equal(expiredResult.kind, 'node_discovery');
  assert.equal(expiredResult.reason, 'node_descriptor_expired');

  customOutbound = (_req, url) => {
    if (url.hostname !== 'relay.example') return undefined;
    return Response.json(
      signedDescriptor('relay.example', descriptorIdentity.privateKey, descriptorIdentity.rawPublic, authority, {
        relay_endpoint: 'wss://wrong.example/v2/ws',
      }),
    );
  };
  const mismatchResult = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 422);
  assert.equal(mismatchResult.kind, 'node_discovery');
  assert.equal(mismatchResult.reason, 'node_descriptor_mismatch');

  // Re-fetching binds enrollment to the settings the operator inspected.
  customOutbound = null;
  const changedKey = await adminPost('/v1/admin/nodes', { ...enrollment, node_key: makeEd25519Identity().publicKey }, 409);
  assert.equal(changedKey.kind, 'conflict');
  assert.equal(changedKey.reason, 'node_settings_changed');
  const changedRoles = await adminPost('/v1/admin/nodes', { ...enrollment, roles: ['relay', 'stun'] }, 409);
  assert.equal(changedRoles.kind, 'conflict');
  assert.equal(changedRoles.reason, 'node_settings_changed');

  for (const configuration of [
    null,
    { ...authority, issuer: 'wrong' },
    { ...authority, url: 'https://other.example' },
    { ...authority, url: 'https://origin.example/v1' },
  ]) {
    customOutbound = (_req, url) => url.hostname === 'relay.example'
      ? Response.json(signedDescriptor('relay.example', descriptorIdentity.privateKey, descriptorIdentity.rawPublic, configuration))
      : undefined;
    const result = await adminPost('/v1/admin/nodes/discover', { url: enrollment.url }, 422);
    assert.equal(result.reason, 'authority_mismatch');
  }
  for (const equivalentURL of ['https://origin.example/', 'https://ORIGIN.example:443/', 'https://API.example:443']) {
    customOutbound = (_req, url) => url.hostname === 'relay.example'
      ? Response.json(signedDescriptor('relay.example', descriptorIdentity.privateKey, descriptorIdentity.rawPublic,
        { ...authority, url: equivalentURL })) : undefined;
    await adminPost('/v1/admin/nodes/discover', { url: enrollment.url });
  }
});

test('enrolling and managing a canary publishes signed revisions and coalesces KV updates', { timeout: 30_000 }, async t => {
  // Blank optional AUTHORITY_ORIGIN binding must be ignored rather than failing URL parsing with 500.
  const { worker, mf, enrollment, node, nodeKey, trust } = await fixture(
    t,
    { AUTHORITY_ORIGIN: '   ' },
    { testControl: true, manualAlarm: true },
  );
  const admin = await initAdmin(worker);

  async function call(path, body, { method = 'POST', status = 200, adminAuth = false, secret, headers = {} } = {}) {
    const reqHeaders = { 'Content-Type': 'application/json' };
    if (adminAuth) {
      reqHeaders.Origin = 'https://localhost';
      reqHeaders.Cookie = admin.cookie;
      reqHeaders['X-CSRF-Token'] = admin.csrf;
    }
    if (secret) reqHeaders.Authorization = 'Bearer ' + secret;
    Object.assign(reqHeaders, headers);
    const response = await worker.fetch('https://localhost' + path, {
      method,
      headers: reqHeaders,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await response.text();
    assert.equal(response.status, status, `${path}: ${text}`);
    return { response, text, value: text && response.headers.get('content-type')?.includes('json') ? JSON.parse(text) : text };
  }

  const kv = await mf.getKVNamespace('DIRECTORY');
  const namespace = await mf.getDurableObjectNamespace('AUTHORITY', 'authority');
  const authority = namespace.get(namespace.idFromName('network-authority-v1'));
  const getAlarm = async () => (await (await authority.fetch('https://authority/__test/alarm')).json()).alarm;
  const directory = async () => (await call('/v1/admin/console', undefined, { method: 'GET', adminAuth: true })).value.directory;

  const detail = async () => (
    await call('/v1/admin/nodes/' + enrollment.node_key, undefined, { method: 'GET', adminAuth: true })
  ).value;

  async function finishDelivery() {
    const response = await authority.fetch('https://authority/__test/finish-delivery');
    assert.equal(response.status, 200);
  }

  // A failed bootstrap write must not count as a failed first attempt for the enrollment.
  await authority.fetch('https://authority/__test/kv-fail', { method: 'POST', body: JSON.stringify({ count: 1 }) });
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  const bootstrap = await directory();
  const failures = { consecutive: 1, fast_retries: 'available' };
  assert.deepEqual(bootstrap.kv_delivery, { state: 'failed', mirror_failures: failures });

  // Hold the mirror write until the transaction receipt has reached the operator.
  await authority.fetch('https://authority/__test/hold-kv');
  const receipt = (await call('/v1/admin/nodes', enrollment, { adminAuth: true })).value;
  const { node: enrolled, directory: committed } = receipt;
  try {
    assert.notEqual(committed.digest, bootstrap.digest);
    assert.equal(committed.listed, true);
    assert.deepEqual(committed.kv_delivery, { state: 'pending', mirror_failures: failures });
    assert.equal(enrolled.state, 'canary');
    assert.equal(enrolled.report_stale, false);
    const pendingDetail = await detail();
    assert.ok(Number.isSafeInteger(receipt.observation) && receipt.observation > 0);
    assert.ok(pendingDetail.observation > receipt.observation);
    assert.deepEqual(pendingDetail.node, enrolled);
    assert.deepEqual(pendingDetail.directory, committed);
    assert.deepEqual((await directory()).kv_delivery, committed.kv_delivery);
  } finally {
    await finishDelivery();
  }
  const head = await directory();
  assert.equal(head.kv_delivery.state, 'delivered');
  assert.equal(head.kv_delivery.mirror_failures, undefined);
  assert.equal(head.digest, committed.digest);
  assert.ok(head.kv_delivery.delivered_at_ms > 0);
  assert.equal(head.validity, 'current');
  const command = { node_key: enrollment.node_key, expected_state: enrolled.state,
    expected_policy_version: enrolled.policy_version, action: { kind: 'activate' } };
  const activation = (await call('/v1/admin/nodes/manage', command, { adminAuth: true })).value;
  assert.ok(activation.observation > receipt.observation);
  assert.equal(activation.node.policy_version, enrolled.policy_version);
  assert.equal(activation.node.state, 'active');
  await finishDelivery();
  const updated = await directory();
  assert.equal(activation.directory.digest, updated.digest);
  assert.equal(updated.serial, head.serial + 1);
  assert.deepEqual(updated.kv_delivery, { state: 'pending' });
  assert.equal(directoryDigest(JSON.parse(await kv.get(KV_DIRECTORY_KEY))), head.digest);
  const publicURL = 'https://localhost/.well-known/windshare-network';
  assert.equal(directoryDigest(await (await worker.fetch(publicURL)).json()), head.digest);
  assert.ok((await getAlarm()) !== null, 'write cooldown must arm a DO alarm for the deferred KV update');

  // A listing can commit before it reaches the mirror. Detail polls must keep
  // that revision visible through a ledger outage and subsequent delivery.
  await authority.fetch('https://authority/__test/alarm-faults', { method: 'POST', body: JSON.stringify({ deliverySql: 1 }) });
  const unavailable = await detail();
  assert.ok(unavailable.observation > activation.observation);
  assert.equal(unavailable.node.state, 'active');
  assert.deepEqual(unavailable.directory, {
    generation: updated.generation, serial: updated.serial, digest: updated.digest,
    listed: true, kv_delivery: { state: 'unavailable' },
  });
  assert.deepEqual((await detail()).directory, { ...unavailable.directory, kv_delivery: updated.kv_delivery });
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  const alarmResponse = await authority.fetch('https://authority/__test/run-alarm', { method: 'POST' });
  assert.equal(alarmResponse.status, 200);
  assert.equal(directoryDigest(JSON.parse(await kv.get(KV_DIRECTORY_KEY))), updated.digest);
  const delivered = (await directory()).kv_delivery;
  assert.equal(delivered.state, 'delivered');
  assert.deepEqual((await detail()).directory, { ...unavailable.directory, kv_delivery: delivered });
  assert.equal(await getAlarm(), null, 'flushed KV update must leave no DO alarm armed');

  const publicHead = await worker.fetch(publicURL);
  assert.equal(publicHead.status, 200);
  assert.equal(directoryDigest(await publicHead.json()), updated.digest);
  const badManageCsrf = await call('/v1/admin/nodes/manage', command, {
    adminAuth: true,
    headers: { 'X-CSRF-Token': 'wrong' },
    status: 403,
  });
  assert.equal(badManageCsrf.value.reason, 'csrf');
  const current = (await call('/v1/admin/nodes', enrollment, { adminAuth: true })).value.node;
  await finishDelivery();
  assert.equal(current.state, 'active');
  const stale = await call('/v1/admin/nodes/manage', command, { adminAuth: true, status: 409 });
  assert.equal(stale.value.reason, 'listing_changed');
  const method = await worker.fetch(publicURL, { method: 'POST' });
  assert.equal(method.status, 405);
  for (const bad of ['{corrupt', ' '.repeat(MAX_DIRECTORY_BYTES + 1)]) {
    await kv.put(KV_DIRECTORY_KEY, bad);
    const fallback = await worker.fetch(publicURL, { headers: { 'Cache-Control': 'max-age=0' } });
    assert.equal(directoryDigest(await fallback.json()), updated.digest);
  }

  // Post-commit KV and alarm-arming failures stay non-fatal on HTTP fleet mutations.
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  await authority.fetch('https://authority/__test/kv-fail', { method: 'POST', body: JSON.stringify({ count: 1 }) });
  await authority.fetch('https://authority/__test/alarm-faults', { method: 'POST', body: JSON.stringify({ setAlarm: 1 }) });
  await call('/v1/admin/nodes/manage', {
    node_key: enrollment.node_key,
    expected_state: current.state,
    expected_policy_version: current.policy_version,
    action: { kind: 'drain' },
  }, { adminAuth: true });
  await finishDelivery();
  const drained = await directory();
  assert.equal(drained.serial, updated.serial + 1);
  assert.deepEqual(drained.kv_delivery, { state: 'failed', mirror_failures: failures });
  assert.equal(await getAlarm(), null);
  const drainedFlush = await authority.fetch('https://authority/__test/run-alarm', { method: 'POST' });
  assert.equal(drainedFlush.status, 200);
  assert.equal(directoryDigest(JSON.parse(await kv.get(KV_DIRECTORY_KEY))), drained.digest);
  assert.equal((await directory()).kv_delivery.state, 'delivered');

  // A transaction can be rolled back after registration produced a session.
  await authority.fetch('https://authority/__test/tx-commit-fail', {
    method: 'POST', body: JSON.stringify({ count: 1 }),
  });
  await call('/v1/accounts', { intent: 'apply', client_secret: randomBytes(32).toString('base64url') }, { status: 503 });

  // All partial indexes exist upfront from ensure_schema(), WITHOUT ROWID removes the
  // redundant TEXT PRIMARY KEY autoindex, and neither challenge issuance nor rate-limit pruning runs DDL.
  const expectedIndexes = [
    'authority_throttle_expiry',
    'registration_email_expiry',
  ];
  const expectedDdlCount = 1 + expectedIndexes.length;
  const beforeOnlineQueries = await (await authority.fetch('https://authority/__test/schema-audit')).json();
  assert.deepEqual(beforeOnlineQueries, {
    indexes: expectedIndexes,
    autoindexes: [],
    withoutRowid: true,
    probeInsertRowsWritten: 1,
    ddlCount: expectedDdlCount,
    ddlInTransaction: 0,
  });
  await call('/v1/admin/settings', {
    registration: 'proof_of_work', global_rate: { burst: 1, refill_seconds: 120 },
  }, { method: 'PATCH', adminAuth: true });
  const resetSqlWrites = () => authority.fetch('https://authority/__test/sql-writes/reset', { method: 'POST' });
  const sqlWrites = async () => (await authority.fetch('https://authority/__test/sql-writes')).json();
  await resetSqlWrites();
  const attempt = { intent: 'apply', client_secret: randomBytes(32).toString('base64url') };
  const powChallenge = (await call('/v1/accounts', attempt, { status: 428 })).value;
  assert.equal(powChallenge.kind, 'verification');
  // Four fresh offers share one network budget across independent DO requests.
  for (let i = 1; i <= 3; i++) {
    await call('/v1/accounts', { intent: 'apply', client_secret: randomBytes(32).toString('base64url') },
      { status: 428, headers: { 'CF-Connecting-IP': '203.0.113.' + i } });
  }
  const limited = await call('/v1/accounts', { intent: 'apply', client_secret: randomBytes(32).toString('base64url') }, { status: 429 });
  assert.equal(limited.value.kind, 'rate_limited');
  assert.ok(limited.value.retry_after > 0 && limited.value.retry_after <= 30);
  assert.equal(limited.response.headers.get('Retry-After'), String(limited.value.retry_after));
  assert.deepEqual(await sqlWrites(), { queries: 0, rowsWritten: 0 }, 'work discovery must not modify durable state');
  const { value: overview } = await call('/v1/admin/nodes', undefined, { method: 'GET', adminAuth: true });
  assert.equal(overview.activity.accounts_created, 0);
  assert.deepEqual(overview.activity.total, {
    requests: 6, server_errors: 1, challenges: 4, rate_limited: 1, other_4xx: 0,
  });
  const { value: hourly } = await call('/v1/admin/history?range=hours', undefined, { method: 'GET', adminAuth: true });
  const registrations = hourly.periods.flatMap(period => period.api?.services ?? []);
  assert.ok(registrations.every(row => row.service === 'registration'));
  for (const key of ['requests', 'server_errors', 'rate_limited']) {
    assert.equal(registrations.reduce((sum, row) => sum + row[key], 0), overview.activity.total[key]);
  }
  const afterOnlineQueries = await (await authority.fetch('https://authority/__test/schema-audit')).json();
  assert.deepEqual(afterOnlineQueries, {
    indexes: expectedIndexes,
    autoindexes: [],
    withoutRowid: true,
    probeInsertRowsWritten: 1,
    ddlCount: expectedDdlCount,
    ddlInTransaction: 0,
  });

  // A transactionSync failure at commit must surface as 503 rather than returning 200
  // for an uncommitted write on both fleet and standard DO routes.
  const drainedSnapshot = await detail();
  await resetSqlWrites();
  await authority.fetch('https://authority/__test/tx-commit-fail', {
    method: 'POST',
    body: JSON.stringify({ count: 1 }),
  });
  await call('/v1/admin/nodes/manage', {
    node_key: enrollment.node_key,
    expected_state: drainedSnapshot.node.state,
    expected_policy_version: drainedSnapshot.node.policy_version,
    action: { kind: 'activate' },
  }, { adminAuth: true, status: 503 });
  const fleetRollbackWrites = await sqlWrites();
  assert.ok(
    fleetRollbackWrites.queries > 0 && fleetRollbackWrites.rowsWritten > 0,
    `expected fleet mutation write before rollback, got ${JSON.stringify(fleetRollbackWrites)}`,
  );
  const afterRollback = await detail();
  assert.ok(afterRollback.observation > drainedSnapshot.observation);
  assert.deepEqual(afterRollback.node, drainedSnapshot.node);
  assert.deepEqual(afterRollback.directory, drainedSnapshot.directory);
  assert.equal((await directory()).serial, drained.serial);
  assert.equal((await directory()).kv_delivery.state, 'delivered');
  assert.equal(await getAlarm(), null);

  // A signed reply can be ready even if the transaction rolls back. Only
  // the committed retry may contribute to the relay trend.
  const heartbeat = Buffer.from(JSON.stringify({
    id: [...randomBytes(16)], node, issuer: [...Buffer.from(trust.root, 'base64url')],
    created_at: Math.floor(Date.now() / 1000),
    body: { kind: 'status', resident_accounts: [], load: {
      applied_policy_version: drainedSnapshot.node.policy_version, resident_shares: 1, active_sessions: 5,
      wire_bytes: 0, forwarded_bytes: 0, admission_refusals: 0,
    } },
  }));
  const signature = sign(null, Buffer.concat([Buffer.from('windshare/node-usage/v3\0'), heartbeat]), nodeKey);
  const report = () => worker.fetch('https://localhost/v1/node/usage', {
    method: 'POST', body: Buffer.concat([heartbeat, signature]),
  });
  const relayMinutes = async () => {
    const { value } = await call('/v1/admin/console', undefined, { method: 'GET', adminAuth: true });
    return value.activity.minutes.flatMap(minute => minute?.relay ?? []);
  };
  await authority.fetch('https://authority/__test/tx-commit-fail', {
    method: 'POST', body: JSON.stringify({ count: 1 }),
  });
  assert.equal((await report()).status, 503);
  assert.deepEqual(await relayMinutes(), []);
  await resetSqlWrites();
  assert.equal((await report()).status, 200);
  assert.deepEqual(await relayMinutes(), [{ reporting_relays: 1, active_sessions: 5, resident_shares: 1, intervals: null }]);
  assert.deepEqual(await sqlWrites(), { queries: 1, rowsWritten: 1 });

  // Removal from the signed head is visible even when both reconciliation and the next read fail.
  await authority.fetch('https://authority/__test/alarm-faults', { method: 'POST', body: JSON.stringify({ deliverySql: 3 }) });
  const { value: withdrawal } = await call('/v1/admin/nodes/manage', {
    node_key: enrollment.node_key,
    expected_state: drainedSnapshot.node.state,
    expected_policy_version: drainedSnapshot.node.policy_version,
    action: { kind: 'disable', early_cutoff: true },
  }, { adminAuth: true });
  assert.equal(withdrawal.node.state, 'disabled');
  assert.equal(withdrawal.directory.listed, false);
  assert.equal(withdrawal.directory.kv_delivery.state, 'unavailable');
  await finishDelivery();
  const disabled = await detail();
  assert.equal(disabled.node.state, 'disabled');
  assert.equal(disabled.directory.listed, false);
  assert.equal(disabled.directory.serial, drained.serial + 1);
  assert.deepEqual(disabled.directory.kv_delivery, { state: 'unavailable' });
  assert.equal(directoryDigest(JSON.parse(await kv.get(KV_DIRECTORY_KEY))), drained.digest);
  assert.deepEqual((await detail()).directory.kv_delivery, { state: 'pending' });

  await resetSqlWrites();
  await authority.fetch('https://authority/__test/tx-commit-fail', {
    method: 'POST',
    body: JSON.stringify({ count: 1 }),
  });
  await call('/v1/admin/settings', { registration: 'automatic' }, { method: 'PATCH', adminAuth: true, status: 503 });
  const settingsRollbackWrites = await sqlWrites();
  assert.ok(
    settingsRollbackWrites.queries > 0 && settingsRollbackWrites.rowsWritten > 0,
    `expected settings mutation write before rollback, got ${JSON.stringify(settingsRollbackWrites)}`,
  );
  // A retry after rollback can recover its offer even at the issuance limit.
  const stillPow = (await call('/v1/accounts', attempt, { status: 428 })).value;
  assert.deepEqual(stillPow, powChallenge);

  // A stale tab can still submit an anonymous policy after another admin
  // withdrew the node. Its receipt must describe that same withdrawal.
  await authority.fetch('https://authority/__test/alarm-faults', { method: 'POST', body: JSON.stringify({ deliverySql: 1 }) });
  const { value: saved } = await call('/v1/admin/nodes/policy', {
    key: enrolled.key, change: { field: 'anonymous_sharing', value: !enrolled.anonymous },
  }, { adminAuth: true, method: 'PUT' });
  assert.equal(saved.node.policy_version, disabled.node.policy_version + 1);
  assert.equal(saved.node.state, 'disabled');
  assert.deepEqual(saved.directory, disabled.directory);
  assert.deepEqual((await detail()).node, saved.node);

  const { value: removal } = await call('/v1/admin/nodes/manage', {
    node_key: enrollment.node_key, expected_state: 'disabled',
    expected_policy_version: saved.node.policy_version, action: { kind: 'remove', early_cutoff: true },
  }, { adminAuth: true });
  assert.equal(removal.removed, enrollment.node_key);
  assert.equal(removal.directory.digest, disabled.directory.digest);
  assert.equal(removal.directory.listed, false);
  const { value: missing } = await call('/v1/admin/nodes/' + enrollment.node_key, undefined, { method: 'GET', adminAuth: true, status: 404 });
  assert.ok(saved.observation > disabled.observation);
  assert.ok(removal.observation > saved.observation);
  assert.ok(missing.observation > removal.observation);
});

test('directory KV publish failures retry via bounded Durable Object alarms and recover cleanly', async t => {
  const { worker, mf, requests } = await fixture(t, {}, { testControl: true, manualAlarm: true });
  const kv = await mf.getKVNamespace('DIRECTORY');
  const namespace = await mf.getDurableObjectNamespace('AUTHORITY', 'authority');
  const authority = namespace.get(namespace.idFromName('network-authority-v1'));

  const getAlarm = async () => (await (await authority.fetch('https://authority/__test/alarm')).json()).alarm;
  const runAlarm = async () => {
    const response = await authority.fetch('https://authority/__test/run-alarm', { method: 'POST' });
    assert.equal(response.status, 200);
  };
  const failKvPuts = async count => {
    const response = await authority.fetch('https://authority/__test/kv-fail', {
      method: 'POST',
      body: JSON.stringify({ count }),
    });
    assert.equal(response.status, 200);
  };

  const admin = await initAdmin(worker);
  const overview = async route => {
    const response = await worker.fetch('https://localhost/v1/admin/' + route, { headers: { Cookie: admin.cookie } });
    assert.equal(response.status, 200);
    return response.json();
  };
  // A transient KV 429 during publish arms a ~2 s DO alarm and recovers on alarm execution.
  await failKvPuts(1);
  requests.length = 0;
  const before = Date.now();
  const initial = await worker.scheduled({ cron: '0 * * * *' });
  assert.equal(initial.outcome, 'ok');
  assert.equal(await kv.get(KV_DIRECTORY_KEY), null);
  assert.equal(requests.length, 0, 'tick should only reconcile KV');
  const firstAlarm = await getAlarm();
  assert.ok(firstAlarm && firstAlarm >= before + 1_500 && firstAlarm <= Date.now() + 5_000, `alarm=${firstAlarm}`);

  await runAlarm();
  const published = await kv.get(KV_DIRECTORY_KEY);
  assert.ok(published, 'alarm retry must publish pending directory snapshot to KV');
  assert.equal(await getAlarm(), null, 'successful alarm retry must leave no alarm armed');

  // Simulate the full alarm sequence without sleeping through the backoff.
  await authority.fetch('https://authority/__test/age-delivery', {
    method: 'POST',
    body: JSON.stringify({ ms: 120_000 }),
  });
  await kv.delete(KV_DIRECTORY_KEY);
  const delays = [2_000, 5_000, 15_000, 60_000, 300_000, 900_000];
  await failKvPuts(delays.length + 1);

  const repairAttempt = await worker.scheduled({ cron: '0 * * * *' });
  assert.equal(repairAttempt.outcome, 'ok');
  const alarm1 = await getAlarm();
  assert.ok(alarm1 !== null, 'first failure must schedule 2 s retry alarm');

  for (const delay of delays.slice(1)) {
    const beforeRetry = Date.now();
    await runAlarm();
    assert.ok(await getAlarm() >= beforeRetry + delay - 500);
  }
  await runAlarm();
  assert.equal(await getAlarm(), null, 'exhausted retries must stop arming DO alarms');
  assert.deepEqual((await overview('console')).directory.kv_delivery, {
    state: 'failed', mirror_failures: { consecutive: delays.length + 1, fast_retries: 'exhausted' },
  });
  assert.equal(await kv.get(KV_DIRECTORY_KEY), null);

  // Once KV recovers, the next scheduled tick repairs KV and leaves no alarm armed.
  const recovered = await worker.scheduled({ cron: '0 * * * *' });
  assert.equal(recovered.outcome, 'ok');
  const delivered = (await overview('console')).directory;
  assert.equal(delivered.kv_delivery.state, 'delivered');
  assert.equal(await kv.get(KV_DIRECTORY_KEY), published);
  assert.equal(await getAlarm(), null);

  const setAlarmFaults = async faults => {
    const response = await authority.fetch('https://authority/__test/alarm-faults', {
      method: 'POST',
      body: JSON.stringify(faults),
    });
    assert.equal(response.status, 200);
  };
  const runAlarmExpectError = async () => {
    const response = await authority.fetch('https://authority/__test/run-alarm', { method: 'POST' });
    assert.equal(response.status, 500);
    return response.json();
  };

  // A ledger outage must leave both the initial snapshot and the refresh usable.
  await setAlarmFaults({ deliverySql: 2 });
  const initialSnapshot = await overview('console');
  const refresh = await overview('nodes');
  const unavailable = { ...delivered, kv_delivery: { state: 'unavailable' } };
  assert.deepEqual(initialSnapshot.directory, unavailable);
  assert.deepEqual(refresh.directory, unavailable);
  assert.deepEqual(refresh.entries, initialSnapshot.node_page.entries);
  assert.deepEqual((await overview('nodes')).directory, delivered);

  // Unexpected SQLite reconciliation errors inside alarm() must propagate Err so Cloudflare retries.
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  await kv.delete(KV_DIRECTORY_KEY);
  await failKvPuts(1);
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  assert.ok((await getAlarm()) !== null);
  await setAlarmFaults({ deliverySql: 1 });
  const sqlFailure = await runAlarmExpectError();
  assert.match(sqlFailure.error, /delivery ledger unavailable/);
  assert.equal(await kv.get(KV_DIRECTORY_KEY), null);
  await runAlarm();
  assert.equal(await kv.get(KV_DIRECTORY_KEY), published);
  assert.equal(await getAlarm(), null);

  // Failing to re-arm a required retry alarm inside alarm() must also propagate Err for runtime retry.
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  await kv.delete(KV_DIRECTORY_KEY);
  await failKvPuts(2);
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  assert.ok((await getAlarm()) !== null);
  await setAlarmFaults({ setAlarm: 1 });
  const rearmFailure = await runAlarmExpectError();
  assert.match(rearmFailure.error, /setAlarm unavailable/);
  assert.equal(await getAlarm(), null);
  assert.equal(await kv.get(KV_DIRECTORY_KEY), null);
  await runAlarm();
  assert.equal(await kv.get(KV_DIRECTORY_KEY), published);
  assert.equal(await getAlarm(), null);

  // Best-effort deleteAlarm failure after a successful publish must not fail reconciliation
  // and must invalidate the cached deadline so a subsequent deferred publish re-arms from storage.
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  await kv.delete(KV_DIRECTORY_KEY);
  await failKvPuts(1);
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  assert.ok((await getAlarm()) !== null);
  await setAlarmFaults({ deleteAlarm: 1 });
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  assert.equal(await kv.get(KV_DIRECTORY_KEY), published);
  assert.ok((await getAlarm()) !== null, 'failed deleteAlarm leaves the existing alarm untouched');
  await authority.fetch('https://authority/__test/alarm', { method: 'DELETE' });
  await authority.fetch('https://authority/__test/age-delivery', { method: 'POST', body: JSON.stringify({ ms: 120_000 }) });
  await kv.delete(KV_DIRECTORY_KEY);
  await failKvPuts(1);
  assert.equal((await worker.scheduled({ cron: '0 * * * *' })).outcome, 'ok');
  assert.ok((await getAlarm()) !== null, 'invalidated deadline cache must re-arm a fresh alarm');
  await runAlarm();
  assert.equal(await kv.get(KV_DIRECTORY_KEY), published);
  assert.equal(await getAlarm(), null);

  // Across multiple scheduled ticks and transactions, the DO instance verifies and caches Signing once.
  const signingReads = await (await authority.fetch('https://authority/__test/signing-reads')).json();
  assert.deepEqual(signingReads, { certificate: 1, seed: 1 });
});
