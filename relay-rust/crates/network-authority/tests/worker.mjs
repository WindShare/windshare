import assert from 'node:assert/strict';
import { createPrivateKey, createPublicKey, randomBytes, sign, verify } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import test from 'node:test';
import { derivePasswordVerifier, fixture } from './local-worker.mjs';

test('the local Worker preserves account and node policy across signed reports and retries', async t => {
  const { worker, mf, trust, keys, nodeKey: privateKey, node, enrollment: proposed } =
    await fixture(t, {}, { testControl: true });
  const namespace = await mf.getDurableObjectNamespace('AUTHORITY', 'authority');
  const authority = namespace.get(namespace.idFromName('network-authority-v1'));
  const resetWrites = () => authority.fetch('https://authority/__test/sql-writes/reset', { method: 'POST' });
  const writes = async () => (await authority.fetch('https://authority/__test/sql-writes')).json();
  const url = new URL('https://localhost');
  const request = (input, options) => worker.fetch(String(input), options);
  const initialization = 'local-initialization-token';
  const enrollment = { ...proposed, zone: 'cn' };
  const adminPassword = 'Local-P2-validation-2026';
  const rotatedAdminPassword = 'Rotated-P2-validation-2026';
  const adminVerifier = derivePasswordVerifier('admin', 'local-operator', adminPassword);
  const wrongAdminVerifier = derivePasswordVerifier('admin', 'local-operator', 'wrong-password-attempt');
  const rotatedAdminVerifier = derivePasswordVerifier('admin', 'local-operator', rotatedAdminPassword);
  const administrator = { username: 'local-operator', password_verifier: adminVerifier };
  let cookie = '';
  let csrf = '';
  async function call(path, body, options = {}) {
    const headers = { Origin: url.origin, ...options.headers };
    if (!Buffer.isBuffer(body)) headers['Content-Type'] = 'application/json';
    if (options.admin) Object.assign(headers, { Cookie: cookie, 'X-CSRF-Token': csrf });
    if (options.secret) headers.Authorization = 'Bearer ' + options.secret;
    Object.assign(headers, options.headers);
    const response = await request(new URL(path, url), {
      method: options.method ?? 'POST', headers,
      body: body === undefined ? undefined : Buffer.isBuffer(body) ? body : JSON.stringify(body),
      signal: AbortSignal.timeout(20_000),
    });
    assert.equal(response.headers.get('cache-control'), 'no-store');
    assert.equal(response.headers.get('access-control-allow-origin'), url.origin);
    const value = response.headers.get('content-type')?.includes('application/json')
      ? await response.json() : await response.text();
    assert.equal(response.status, options.status ?? 200, JSON.stringify(value));
    return { response, value };
  }
  const consolePage = await request(new URL('/console', url), { signal: AbortSignal.timeout(20_000) });
  assert.equal(consolePage.status, 200);
  assert.equal(consolePage.headers.get('cache-control'), 'no-store');
  const consoleHtml = await consolePage.text();
  const assetPath = consoleHtml.match(/src="(\/assets\/[^"]+)"/)?.[1];
  assert(assetPath, 'expected hashed console asset in /console HTML');
  const consoleAsset = await request(new URL(assetPath, url), { signal: AbortSignal.timeout(20_000) });
  assert.equal(consoleAsset.status, 200);
  assert.equal(consoleAsset.headers.get('cache-control'), 'public, max-age=31536000, immutable');
  const initialized = await request(new URL('/v1/admin/initialize', url), {
    method: 'POST', headers: { Origin: url.origin, 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...administrator, token: initialization }),
  });
  assert([200, 403].includes(initialized.status), await initialized.text());
  const login = await call('/v1/admin/login', administrator);
  cookie = login.response.headers.get('set-cookie').split(';')[0];
  csrf = login.value.csrf;
  assert.match(login.response.headers.get('set-cookie'), /HttpOnly; Secure; SameSite=Strict/);
  await call('/v1/admin/initialize', { ...administrator, token: initialization }, { status: 403 });
  const badCsrf = await call('/v1/admin/settings', {}, {
    admin: true, method: 'PATCH', headers: { 'X-CSRF-Token': 'invalid' }, status: 403,
  });
  assert.equal(badCsrf.value.reason, 'csrf');
  const badPasswordChange = await call('/v1/admin/password', {
    current_password_verifier: wrongAdminVerifier, new_password_verifier: rotatedAdminVerifier,
  }, { admin: true, status: 403 });
  assert.equal(badPasswordChange.value.reason, 'credentials');
  const oldCookie = cookie;
  const oldCsrf = csrf;
  const changedPassword = await call('/v1/admin/password', {
    current_password_verifier: adminVerifier, new_password_verifier: rotatedAdminVerifier,
  }, { admin: true });
  cookie = changedPassword.response.headers.get('set-cookie').split(';')[0];
  csrf = changedPassword.value.csrf;
  await call('/v1/admin/console', undefined, {
    method: 'GET', headers: { Cookie: oldCookie, 'X-CSRF-Token': oldCsrf }, status: 403,
  });
  await call('/v1/admin/login', administrator, { status: 403 });
  await call('/v1/admin/login', { username: administrator.username, password_verifier: rotatedAdminVerifier });
  const restoredPassword = await call('/v1/admin/password', {
    current_password_verifier: rotatedAdminVerifier, new_password_verifier: adminVerifier,
  }, { admin: true });
  cookie = restoredPassword.response.headers.get('set-cookie').split(';')[0];
  csrf = restoredPassword.value.csrf;
  const dismissedReviews = await call('/v1/admin/reviews/dismiss', { count: 1000 }, { admin: true });
  assert.deepEqual(dismissedReviews.value, []);
  await call('/v1/admin/reviews/dismiss', { count: 0 }, { admin: true, status: 400 });
  const missingCookie = await call('/v1/admin/logout', {}, {
    admin: true, headers: { Cookie: '' }, status: 403,
  });
  assert.equal(missingCookie.value.reason, 'administrator_session');
  const consoleState = (await call('/v1/admin/console', undefined, { admin: true, method: 'GET' })).value;
  assert.equal(consoleState.username, administrator.username);
  assert.equal(consoleState.activity.total.requests, 0, 'operator activity must not count as API traffic');
  assert.equal(consoleState.today.api, null);
  assert.equal(consoleState.today.relay, null);
  assert.equal(consoleState.activity.window_seconds, 900);
  assert.equal(consoleState.activity.minutes.length, 15);
  assert.ok(consoleState.activity.minutes.every(point => point === null));
  assert.deepEqual(consoleState.blocks, { version: 0, shares: [], accounts: [] });
  assert.equal(consoleState.restrictions, undefined);
  await call('/v1/admin/settings', { registration: 'automatic' }, { admin: true, method: 'PATCH' });
  const secret = randomBytes(32).toString('base64url');
  const first = (await call('/v1/accounts', { intent: 'apply', client_secret: secret })).value;
  const repeated = (await call('/v1/accounts', { intent: 'apply', client_secret: secret })).value;
  assert.deepEqual(repeated.account, first.account);
  assert.deepEqual(repeated.credential, first.credential);
  const refreshed = (await call('/v1/accounts/ticket', {}, { secret })).value;
  assert.deepEqual(refreshed.credential, first.credential);
  const username = 'probe-' + randomBytes(6).toString('hex');
  const accountVerifier = derivePasswordVerifier('account', username, adminPassword);
  await call('/v1/accounts/password', { username, password_verifier: accountVerifier }, { secret });
  const second = (await call('/v1/accounts/login', { username, password_verifier: accountVerifier })).value;
  assert.deepEqual(second.account, first.account);
  assert.notDeepEqual(second.credential, first.credential);
  const enrolled = (await call('/v1/admin/nodes', enrollment, { admin: true })).value.node;
  assert(enrolled.admission === 'accepting' && !enrolled.anonymous && enrolled.policy_version === 1);
  const update = (field, value) => call('/v1/admin/nodes/policy', { key: node, change: { field, value } }, { admin: true, method: 'PUT' });
  const policy = (await update('anonymous_sharing', true)).value;
  assert.equal(policy.node.anonymous, true);
  assert.equal(policy.node.policy_version, enrolled.policy_version + 1);
  assert.equal(policy.directory.listed, true);
  await call('/v1/admin/nodes/policy', { key: node, change: { field: 'admission', value: 'accepting' } }, { admin: true, method: 'PUT', status: 400 });
  const existing = (await call('/v1/admin/nodes', enrollment, { admin: true })).value.node;
  assert.equal(existing.spec.zone, 'cn');
  assert(existing.admission === 'accepting' && existing.anonymous && existing.policy_version === 2);
  const build = { release: 'v0.1.7', commit: '0123456789abcdef0123456789abcdef01234567' };
  const initialLoad = {
    applied_policy_version: 2, resident_shares: 0, active_sessions: 0,
    wire_bytes: 0, forwarded_bytes: 0, admission_refusals: 0,
  };
  const batch = {
    id: [...randomBytes(16)], node, issuer: [...Buffer.from(trust.root, 'base64url')],
    created_at: Math.floor(Date.now() / 1000),
    body: { kind: 'status', resident_accounts: [first.account], build, load: initialLoad },
  };
  const onlineSeed = (await readFile(join(keys, 'online-1.seed'), 'utf8')).trim();
  const onlineKey = createPublicKey(createPrivateKey({ key: Buffer.concat([
    Buffer.from('302e020100300506032b657004220420', 'hex'), Buffer.from(onlineSeed, 'base64url'),
  ]), type: 'pkcs8', format: 'der' }));
  async function nodeRequest(path, requestDomain, responseDomain, value, options = {}) {
    const body = Buffer.from(JSON.stringify(value));
    const signature = sign(null, Buffer.concat([Buffer.from(requestDomain), body]), privateKey);
    const reply = (await call(path, Buffer.concat([body, signature]), options)).value;
    if ((options.status ?? 200) !== 200) return reply;
    const envelope = Buffer.from(reply.body, 'base64url');
    assert(verify(null, Buffer.concat([Buffer.from(responseDomain), envelope.subarray(0, -64)]),
      onlineKey, envelope.subarray(-64)));
    const decoded = JSON.parse(envelope.subarray(0, -64));
    assert.deepEqual(decoded.request, value.id);
    return decoded.result;
  }
  const usage = (value, options) => nodeRequest('/v1/node/usage',
    'windshare/node-usage/v3\0', 'windshare/authority-response/v4\0', value, options);
  const status = () => usage({ ...batch, id: [...randomBytes(16)] });
  const initial = await status();
  assert.equal(initial.kind, 'status');
  assert.equal(initial.acknowledged_seq, 0);
  const adminGet = { admin: true, method: 'GET' };
  const accountsEndpoint = '/v1/admin/accounts';
  const accountId = Buffer.from(first.account).toString('base64url');
  const accountDetail = accountsEndpoint + '/' + accountId;
  await call(accountsEndpoint + '?after=invalid', undefined, { method: 'GET', status: 403 });
  const { value: accounts } = await call(accountsEndpoint, undefined, adminGet);
  const registered = accounts.entries.find(entry => Buffer.from(entry.id).equals(Buffer.from(first.account)));
  assert.equal(registered?.username, username);
  const { value: foundAccount } = await call(accountsEndpoint + '/lookup?q=' + username, undefined, adminGet);
  assert.deepEqual(foundAccount, registered);
  await call(accountsEndpoint + '/lookup?q=', undefined, { ...adminGet, status: 400 });
  await call(accountsEndpoint + '/' + Buffer.alloc(16).toString('base64url'), undefined, { ...adminGet, status: 400 });
  const nodesEndpoint = '/v1/admin/nodes';
  const encodedNodeKey = Buffer.from(node).toString('base64url');
  await call(nodesEndpoint, undefined, { method: 'GET', status: 403 });
  const { value: fleet } = await call(nodesEndpoint, undefined, adminGet);
  assert.deepEqual(Object.keys(fleet).sort(), ['account_count', 'activity', 'daily_relay_usage', 'directory', 'entries', 'next_cursor', 'observation', 'today']);
  assert.ok(fleet.observation > consoleState.observation);
  assert.equal(fleet.daily_relay_usage.length, 7);
  assert.ok(fleet.daily_relay_usage.every(row => row.accounts === 0 && row.bytes === '0'));
  assert.equal(fleet.today.api.accounts_created, 1);
  assert.equal(fleet.today.api.requests, fleet.activity.total.requests);
  assert.equal(fleet.today.relay.traffic, null);
  assert.equal(fleet.today.start, fleet.activity.sampled_at - fleet.activity.sampled_at % 86400);
  assert.equal(fleet.activity.accounts_created, 1, 'a registration retry must not count twice');
  assert.equal(fleet.activity.total.requests, 6);
  await call('/v1/admin/quota', undefined, { method: 'GET', status: 403 });
  const quota = await call('/v1/admin/quota', undefined, adminGet);
  assert.deepEqual(quota.value, { status: 'unconfigured' });
  const history = '/v1/admin/history?range=';
  await call(history + 'hours', undefined, { method: 'GET', status: 403 });
  await call(history + 'week', undefined, { ...adminGet, status: 400 });
  await call(history + 'days&node=invalid', undefined, { ...adminGet, status: 400 });
  const { value: hourly } = await call(history + 'hours', undefined, adminGet);
  assert.equal(hourly.periods.length, 24);
  assert.equal(hourly.periods.reduce((n, p) => n + (p.api?.accounts_created ?? 0), 0), 1);
  assert.equal(hourly.periods.reduce((n, p) => n + (p.api?.requests ?? 0), 0), 6);
  assert.equal(hourly.periods.find(p => p.relay).relay.traffic, null);
  const { value: daily } = await call(history + 'days&node=' + encodedNodeKey, undefined, adminGet);
  assert.equal(daily.periods.length, 30);
  assert.equal(daily.daily_relay_usage, null);
  assert.ok(daily.periods.every(p => !p.api));
  assert.equal(daily.periods.find(p => p.relay).relay.peak_active_sessions, 0);
  const period = daily.periods.find(p => p.relay);
  const comparison = history + 'days&start=' + period.start;
  await call(comparison, undefined, { method: 'GET', status: 403 });
  await call(comparison + '&node=' + encodedNodeKey, undefined, { ...adminGet, status: 400 });
  await call(history + 'hours&start=invalid', undefined, { ...adminGet, status: 400 });
  const { value: compared } = await call(comparison, undefined, adminGet);
  assert.deepEqual(Object.keys(compared.nodes), [encodedNodeKey]);
  assert.deepEqual(compared.nodes[encodedNodeKey].relay, period.relay);
  assert.equal(compared.nodes[encodedNodeKey].api, null);
  const minutes = fleet.activity.minutes.filter(Boolean);
  assert.deepEqual(minutes.flatMap(minute => minute.relay ?? []), [
    { reporting_relays: 1, active_sessions: 0, resident_shares: 0, intervals: null },
  ]);
  for (const key of ['requests', 'server_errors', 'rate_limited', 'accounts_created']) {
    const total = key === 'accounts_created' ? fleet.activity.accounts_created : fleet.activity.total[key];
    assert.equal(minutes.reduce((sum, minute) => sum + minute[key], 0), total);
  }
  assert.deepEqual(Object.fromEntries(fleet.activity.services.map(row => [row.service, row.requests])), {
    registration: 2, login: 1, tickets: 1, accounts: 1, devices: 0, nodes: 1,
  });
  for (const { service, ...counts } of fleet.activity.services) {
    const rows = minutes.flatMap(minute => minute.services).filter(row => row.service === service);
    assert.ok(rows.every(row => row.requests > 0));
    for (const [key, count] of Object.entries(counts)) {
      assert.equal(rows.reduce((sum, row) => sum + row[key], 0), count, service + '.' + key);
    }
  }
  assert.equal(fleet.account_count, consoleState.account_count + 1);
  assert(fleet.directory.keys.includes(encodedNodeKey));
  assert.deepEqual(fleet.entries.find(entry => entry.spec.node_key === encodedNodeKey).report.load, initialLoad);
  const nodeDetail = nodesEndpoint + '/' + encodedNodeKey;
  await call(nodeDetail, undefined, { method: 'GET', status: 403 });
  const { value: { node: inspected, directory, observation } } = await call(nodeDetail, undefined, adminGet);
  assert.ok(observation > fleet.observation);
  assert.equal(directory.digest, fleet.directory.digest);
  assert.equal(policy.directory.digest, directory.digest);
  assert.equal(directory.listed, true);
  assert.deepEqual(directory.kv_delivery, fleet.directory.kv_delivery);
  assert.deepEqual(inspected.key, node);
  assert.equal(inspected.policy_version, existing.policy_version);
  assert.deepEqual(inspected.report.build, build);
  assert.deepEqual(inspected.report.load, initialLoad);
  const liveLoad = { ...initialLoad, active_sessions: 3 };
  await usage({
    ...batch,
    id: [...randomBytes(16)],
    created_at: batch.created_at + 1,
    body: { kind: 'status', resident_accounts: [first.account], build, load: liveLoad },
  });
  const reenrolled = (await call('/v1/admin/nodes', enrollment, { admin: true })).value.node;
  assert.deepEqual(reenrolled.report.load, liveLoad);
  const { value: nextNodes } = await call(nodesEndpoint + '?after=' + encodedNodeKey, undefined, adminGet);
  assert(!nextNodes.entries.some(item => Buffer.from(item.key).equals(Buffer.from(node))));
  assert.equal(nextNodes.directory, undefined);
  assert.equal(nextNodes.activity, undefined);
  assert.equal(nextNodes.today, undefined);
  assert.equal(nextNodes.daily_relay_usage, undefined);
  await call(nodesEndpoint + '?after=invalid', undefined, { ...adminGet, status: 400 });
  const { value: missingNode } = await call(nodesEndpoint + '/' + Buffer.from(randomBytes(32)).toString('base64url'),
    undefined, { ...adminGet, status: 404 });
  assert.equal(missingNode.kind, 'node_not_found');
  assert.ok(nextNodes.observation > observation);
  assert.ok(missingNode.observation > nextNodes.observation);
  const allowance = initial.entitlements[0].entitlement;
  const day = Math.floor(batch.created_at / 86400);
  const report = {
    ...batch,
    body: { kind: 'usage', seq: 1, records: [{ account: first.account, day, bytes: 12345, priority_intervals_ms: [[0, 2000]] }] },
  };
  await usage({
    ...batch,
    id: [...randomBytes(16)],
    body: { kind: 'usage', seq: 1, records: [{ account: first.account, day, bytes: 12345 }], build },
  }, { status: 400 });
  const receipt = { kind: 'usage_received', acknowledged_seq: 1 };
  const dailyUsage = async path => (await call(path, undefined, adminGet)).value.daily_relay_usage;
  await authority.fetch('https://authority/__test/tx-commit-fail', {
    method: 'POST', body: JSON.stringify({ count: 1 }),
  });
  await usage(report, { status: 503 });
  assert.deepEqual(await dailyUsage(nodesEndpoint), fleet.daily_relay_usage);
  await resetWrites();
  assert.deepEqual(await usage(report), receipt);
  // One account balance, one cursor and a single network summary.
  assert.deepEqual(await writes(), { queries: 3, rowsWritten: 3 });
  const lookup = await usage({
    ...batch,
    id: [...randomBytes(16)],
    body: { kind: 'entitlement_lookup', accounts: [first.account] },
  });
  assert.equal(lookup.kind, 'entitlements');
  assert.equal(lookup.entitlements[0].entitlement.remaining_priority_seconds, allowance.remaining_priority_seconds - 2);
  assert.deepEqual((await call(nodeDetail, undefined, adminGet)).value.node.report, reenrolled.report);
  const afterFirst = await status();
  assert.equal(afterFirst.acknowledged_seq, 1);
  const remaining = afterFirst.entitlements[0].entitlement.remaining_bytes;
  assert.equal(remaining, allowance.remaining_bytes - 12345);
  await resetWrites();
  assert.deepEqual(await usage(report), receipt);
  assert.deepEqual(
    await usage({
      ...batch,
      id: [...randomBytes(16)],
      body: { kind: 'usage', seq: 1, records: [{ account: first.account, day, bytes: 999 }] },
    }),
    { kind: 'usage_conflict', acknowledged_seq: 1 },
  );
  assert.deepEqual(await writes(), { queries: 0, rowsWritten: 0 });
  assert.deepEqual(
    await usage({
      ...batch,
      id: [...randomBytes(16)],
      body: { kind: 'usage', seq: 2, records: [
        { account: first.account, day: day - 1, bytes: 6789 },
        { account: first.account, day: day - 2, bytes: 100 },
      ] },
    }),
    { kind: 'usage_received', acknowledged_seq: 2 },
  );
  await usage(report, { status: 400 });
  await usage({
    ...batch,
    id: [...randomBytes(16)],
    body: { kind: 'usage', seq: 4, records: [{ account: first.account, day, bytes: 1 }] },
  }, { status: 400 });
  assert.deepEqual(await writes(), { queries: 4, rowsWritten: 4 });
  await resetWrites();
  const days = await dailyUsage(nodesEndpoint);
  assert.deepEqual(days.slice(0, 3), [
    { day, bytes: '12345', accounts: 1 },
    { day: day - 1, bytes: '6789', accounts: 1 },
    { day: day - 2, bytes: '100', accounts: 1 },
  ]);
  assert.deepEqual(await dailyUsage('/v1/admin/console'), days);
  assert.deepEqual(await writes(), { queries: 0, rowsWritten: 0 });
  const afterSecond = await status();
  assert.equal(afterSecond.acknowledged_seq, 2);
  assert.equal(afterSecond.entitlements[0].entitlement.remaining_bytes, remaining);
  assert.equal(afterSecond.entitlements[0].entitlement.remaining_priority_seconds, allowance.remaining_priority_seconds - 2);
  assert.deepEqual(afterSecond.sync, { block_version: 0, revocation_seq: 0 });
  const revoke = '/v1/accounts/credentials/revoke';
  const pickup = '/v1/accounts/pairing-ticket';
  await call(pickup, [], { secret, status: 400 });
  await call(pickup, { account: first.account }, { secret, status: 400 });
  await call(revoke, { credential: first.credential, extra: 1 }, { secret: second.credential_secret, status: 400 });
  for (let attempt = 0; attempt < 2; attempt++) {
    await call(revoke, { credential: first.credential }, { secret: second.credential_secret });
  }
  assert.deepEqual((await status()).sync, { block_version: 0, revocation_seq: 1 });
  assert.equal((await call('/v1/admin/blocks?version=0', undefined, adminGet)).value, null);
  const revocations = (body, options) => nodeRequest('/v1/node/revocations',
    'windshare/node-revocations/v1\0', 'windshare/revocations/v1\0',
    { id: [...randomBytes(16)], node, issuer: batch.issuer, body }, options);
  const log = await revocations({ kind: 'pull', since_seq: 0 });
  assert.equal(log.kind, 'page');
  assert.equal(log.more, false);
  assert.equal(log.entries.length, 1);
  assert.equal(log.entries[0].seq, 1);
  assert.deepEqual(log.entries[0].credential, first.credential);
  assert(log.entries[0].expires_at >= batch.created_at + 48 * 3600);
  assert.deepEqual(await revocations({ kind: 'check', credentials: [first.credential] }),
    { kind: 'checked', revoked: [first.credential] });
  await revocations({ kind: 'check', credentials: [first.credential, first.credential] }, { status: 400 });
  await call('/v1/accounts/ticket', {}, { secret, status: 403 });
  await call(pickup, {}, { secret, status: 403 });
  await call(pickup, {}, { secret: second.credential_secret });
  await call('/v1/accounts/ticket', {}, { secret: second.credential_secret });
  const share = [...randomBytes(12)];
  assert.equal(consoleState.reports, undefined);
  assert.equal((await request(new URL('/report', url))).status, 404);
  assert.equal((await request(new URL('/v1/reports', url), {
    method: 'POST',
    headers: { Origin: url.origin, 'Content-Type': 'application/json' },
    body: JSON.stringify({ share, reason: 'removed endpoint probe' }),
  })).status, 404);
  assert.equal((await request(new URL('/v1/admin/reports', url), {
    method: 'GET',
    headers: { Origin: url.origin, Cookie: cookie },
  })).status, 404);
  await call('/v1/admin/blocks', { kind: 'account', id: first.account, blocked: true }, { admin: true });
  await call('/v1/accounts/ticket', {}, { secret: second.credential_secret, status: 403 });
  await call(pickup, {}, { secret: second.credential_secret, status: 403 });
  const blocked = await status();
  const { value: account } = await call(accountDetail, undefined, adminGet);
  assert(account.blocked && account.has_password);
  assert.equal(account.block_version, blocked.sync.block_version);
  assert.deepEqual(account.recent_usage.find(entry => entry.day === day), { day, bytes: 12345, priority_seconds: 2 });
  const requestPage = version => nodeRequest('/v1/node/blocks',
    'windshare/node-blocks/v1\0', 'windshare/block-page/v1\0',
    { id: [...randomBytes(16)], node, issuer: batch.issuer, version, after: null });
  const page = await requestPage(blocked.sync.block_version);
  assert.equal(page.kind, 'page');
  assert(page.entries.some(entry => entry.kind === 'account' && Buffer.from(entry.id).equals(Buffer.from(first.account))));
  assert.equal(page.entries.length, 1);
  assert.equal(blocked.sync.revocation_seq, 1);
  await call('/v1/admin/blocks', { kind: 'account', id: first.account, blocked: false }, { admin: true });
  assert.deepEqual(await requestPage(blocked.sync.block_version),
    { kind: 'superseded', version: blocked.sync.block_version + 1 });
  await call('/v1/accounts/ticket', {}, { secret: second.credential_secret });
  await call('/v1/accounts/ticket', {}, { secret, status: 403 });
  const blocksEndpoint = '/v1/admin/blocks';
  await call(blocksEndpoint, undefined, { method: 'GET', status: 403 });
  await call(blocksEndpoint + '?version=invalid', undefined, { ...adminGet, status: 400 });
  const blocksSince = version => call(blocksEndpoint + '?version=' + version, undefined, adminGet);
  const shareBlock = blocked => call(blocksEndpoint, { kind: 'share', id: share, blocked }, { admin: true });
  for (const restricted of [true, false]) {
    const { value } = await shareBlock(restricted);
    assert.deepEqual((await blocksSince(value.version - 1)).value, value);
    assert.equal((await blocksSince(value.version)).value, null);
    const { entries } = await requestPage(value.version);
    assert.equal(entries.some(entry => entry.kind === 'share' && Buffer.from(entry.id).equals(Buffer.from(share))), restricted);
  }
  assert.equal((await request(new URL('/v1/blocks', url))).status, 404);
  const logout = await call('/v1/admin/logout', {}, { admin: true });
  assert.match(logout.response.headers.get('set-cookie'), /Max-Age=0/);
  const revokedSession = await call('/v1/admin/console', undefined, { admin: true, method: 'GET', status: 403 });
  assert.equal(revokedSession.value.reason, 'administrator_session');
  console.log(JSON.stringify({
    event: 'authority_worker_probe_passed', account: Buffer.from(first.account).toString('base64url'),
    node: Buffer.from(node).toString('base64url'), checks: [
      'one-time initialization', 'session cookies and CORS', 'idempotent registration', 'stable refresh identity',
      'password login', 'concurrent node policy updates', 'idempotent enrollment', 'signed node reports', 'idempotent UTC usage', 'independent revocation',
      'operator account and node reads', 'account block and restoration', 'node share restrictions',
    ],
  }));
});
