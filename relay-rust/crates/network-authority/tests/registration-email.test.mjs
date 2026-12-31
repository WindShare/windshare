import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import test from 'node:test';
import { startMailWorker } from './local-mail.mjs';
import { derivePasswordVerifier } from './local-worker.mjs';

test('the Worker isolates registration email challenges while tracking retries', async t => {
  const mail = await startMailWorker(t);
  let { worker } = mail;
  let cookie = '';
  let csrf = '';
  async function call(path, body, { status = 200, method = 'POST', admin = false, source, bearer } = {}) {
    const headers = { 'Content-Type': 'application/json', Origin: 'https://localhost' };
    if (bearer) headers.Authorization = 'Bearer ' + bearer;
    if (source) headers['CF-Connecting-IP'] = source;
    if (admin) Object.assign(headers, { Cookie: cookie, 'X-CSRF-Token': csrf });
    const response = await worker.fetch('https://localhost' + path,
      { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    const value = await response.json();
    assert.equal(response.status, status, JSON.stringify(value));
    if (value.kind === 'rate_limited') assert.equal(response.headers.get('Retry-After'), String(value.retry_after));
    return { response, value };
  }
  const operator = {
    username: 'local-operator',
    password_verifier: derivePasswordVerifier('admin', 'local-operator', 'Local-P2-validation-2026'),
  };
  const initialized = await call('/v1/admin/initialize', { ...operator, token: 'local-initialization-token' });
  cookie = initialized.response.headers.get('set-cookie').split(';')[0];
  const console = (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value;
  csrf = console.csrf;
  assert.equal(console.mail.state, 'configured');
  assert.equal(console.mail.verified_at, null);
  assert.equal(console.mail.delivery.state, 'needs_test');
  assert.equal(console.last_mail_failure, null);
  assert.equal(console.settings.registration, 'by_account_count');
  assert.equal(console.registration_mode, 'automatic');
  const secret = randomBytes(32).toString('base64url');
  const otherSecret = randomBytes(32).toString('base64url');
  const thirdSecret = randomBytes(32).toString('base64url');
  const register = async (challenge, solution, { status, source, clientSecret = secret } = {}) =>
    (await call('/v1/accounts', { client_secret: clientSecret, intent: challenge === undefined ? 'apply' : 'verify', challenge, solution }, { status, source })).value;
  const inspection = await call('/v1/accounts', { intent: 'inspect', client_secret: secret }, { status: 428 });
  assert.deepEqual(inspection.value, { kind: 'registration_available' });
  const email = async (body, options) => {
    const challenge = (await call('/v1/accounts/email', body, options)).value;
    const [local, domain] = body.email.split('@');
    return { challenge, code: await mail.takeCode(`${local}@${domain.toLowerCase()}`) };
  };

  const patchSettings = body => call('/v1/admin/settings', body, { method: 'PATCH', admin: true });
  const policy = async () => (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value;
  const testAddress = { email: 'operator@gmail.com' };
  const probe = '/v1/admin/public-mail';
  await call(probe, testAddress, { status: 403 });
  await call('/v1/admin/settings', { registration: 'email' }, { method: 'PATCH', admin: true, status: 400 });

  // A verified destination can receive even when the account cannot send to anyone else.
  worker = await mail.reconfigure(config => {
    config.email.send_email[0].allowed_destination_addresses = [testAddress.email];
  });
  const testOptions = { admin: true, source: '198.51.100.80' };
  await call(probe, testAddress, { ...testOptions, status: 503 });
  assert.equal((await policy()).mail.delivery.state, 'needs_test');
  assert.deepEqual(await mail.unread(), []);
  worker = await mail.reconfigure(() => {});
  const { address, challenge } = (await call(probe, testAddress, testOptions)).value;
  assert.match(address, /^operator\+ws[0-9a-f]+@gmail\.com$/);
  const proof = { email: address, challenge: challenge.id, code: await mail.takeCode(address) };
  await call(probe + '/verify', { ...proof, code: 'wrong' }, { admin: true, status: 400 });
  assert.equal((await policy()).mail.delivery.state, 'needs_test');
  const receipt = (await call(probe + '/verify', proof, { admin: true })).value;
  assert.equal(receipt.mail.delivery.state, 'ready');
  assert.equal(receipt.mail.sender, console.mail.sender);
  assert.ok(receipt.mail.verified_at > 0);
  assert.equal(receipt.registration_mode, 'automatic');
  assert.deepEqual((await policy()).mail, receipt.mail);

  // Unauthenticated registration mail stays disabled while registration mode is not email.
  const disabled = await call('/v1/accounts/email', { email: 'alice@qq.com', client_secret: secret }, { status: 403 });
  assert.equal(disabled.value.kind, 'denied');
  assert.equal(disabled.value.reason, 'email_registration_disabled');
  assert.deepEqual(await mail.unread(), []);

  const override = await patchSettings({ registration: 'email' });
  assert.equal(override.value.registration_mode, 'email');
  const daily_bytes = console.settings.daily_bytes + 1;
  const quota = await patchSettings({ daily_bytes });
  assert.equal(quota.value.registration_mode, 'email');
  assert.deepEqual(quota.value.settings, { ...console.settings, registration: 'email', daily_bytes });

  const verificationRequired = { status: 428 };
  const alice = { email: 'alice@qq.com', client_secret: secret };
  const bob = { email: 'bob@qq.com', client_secret: otherSecret };

  const missingSecret = { email: alice.email };
  for (const body of [missingSecret, { ...missingSecret, client_secret: null }]) {
    const rejected = await call('/v1/accounts/email', body, { status: 400 });
    assert.equal(rejected.value.kind, 'invalid');
  }
  assert.deepEqual(await mail.unread(), []);

  const first = await email(alice);
  assert.ok(Number.isSafeInteger(first.challenge.delivery_revision) && first.challenge.delivery_revision > 0);
  // Both attempts share the Worker's local source and must keep their own codes.
  const other = await email(bob);
  assert.equal((await register(other.challenge.id, other.code, verificationRequired)).challenge.id, '');
  assert.equal((await register('unknown', 'typo', verificationRequired)).challenge.id, '');

  // Each retry is its own Durable Object transaction, so the attempts must persist.
  for (let attempt = 1; attempt < 5; attempt++) {
    assert.deepEqual(await register(first.challenge.id, 'typo', verificationRequired), { kind: 'verification', challenge: first.challenge });
  }
  assert.equal((await register(first.challenge.id, 'typo', verificationRequired)).challenge.id, '');
  assert.equal((await register(first.challenge.id, first.code, verificationRequired)).challenge.id, '');

  const second = await email(alice);
  assert.ok(second.challenge.delivery_revision > first.challenge.delivery_revision);
  assert.equal((await call('/v1/accounts/email', bob, { status: 429 })).value.kind, 'rate_limited');
  assert.deepEqual(await register(second.challenge.id, 'typo', verificationRequired), { kind: 'verification', challenge: second.challenge });
  assert.equal((await register(first.challenge.id, 'typo', verificationRequired)).challenge.id, '');
  // The code follows the setup secret across a change of network.
  const completed = await register(second.challenge.id, second.code, { source: '203.0.113.7' });
  assert.equal(completed.profile.email, alice.email);
  for (const email of ['different@qq.com', 'different@example.org']) {
    const retry = await call('/v1/accounts/email', { ...alice, email }, { status: 409 });
    assert.deepEqual(retry.value, { kind: 'registration_issued' });
  }
  assert.deepEqual(await mail.unread(), []);
  assert.equal((await register(other.challenge.id, other.code, { clientSecret: otherSecret })).profile.email, bob.email);

  // Re-verifying Alice's canonical mailbox from a fresh device recovers her account instead of minting a new one.
  await patchSettings({ source_rate: { burst: 1, refill_seconds: 600 } });
  const recoverySource = '198.51.100.31';
  const recoveredCode = await email(
    { email: 'Alice+reinstall@QQ.COM', client_secret: thirdSecret },
    { source: recoverySource },
  );
  // A policy change must not reinterpret delivery answers as new registrations.
  await patchSettings({ registration: 'automatic' });
  for (const intent of ['inspect', 'apply']) {
    const late = await call('/v1/accounts', { intent, client_secret: thirdSecret }, verificationRequired);
    assert.deepEqual(late.value, { kind: 'verification', challenge: recoveredCode.challenge });
  }
  const stale = await register(first.challenge.id, first.code, { clientSecret: thirdSecret, status: 409 });
  assert.deepEqual(stale, { kind: 'registration_changed' });
  const retryCode = await register(recoveredCode.challenge.id, 'typo', { clientSecret: thirdSecret, status: 428 });
  assert.deepEqual(retryCode.challenge, recoveredCode.challenge);
  const recovered = await register(recoveredCode.challenge.id, recoveredCode.code, {
    clientSecret: thirdSecret, source: recoverySource,
  });
  assert.deepEqual(recovered.account, completed.account);
  assert.notDeepEqual(recovered.credential, completed.credential);
  const afterRecovery = (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value;
  assert.equal(afterRecovery.account_count, 2);
  assert.equal(afterRecovery.activity.accounts_created, 2);
  assert.equal(afterRecovery.activity.total.rate_limited, 1);
  assert.equal(afterRecovery.activity.total.server_errors, 0);
  // Recovery spends a registration slot, but the issued device can still retry.
  const limited = await register(undefined, undefined, {
    clientSecret: randomBytes(32).toString('base64url'), source: recoverySource, status: 429,
  });
  assert.equal(limited.kind, 'rate_limited');
  const repeated = await register(undefined, undefined, { clientSecret: thirdSecret, source: recoverySource });
  assert.deepEqual(repeated.credential, recovered.credential);
  await patchSettings({ registration: 'email', source_rate: console.settings.source_rate });

  // Rotating IPs targeting the same canonical Gmail mailbox hits the per-recipient limit after burst 3.
  for (const [idx, alias] of ['target@gmail.com', 'T.a.r.g.e.t+1@googlemail.com', 'target+2@gmail.com'].entries()) {
    await email(
      { email: alias, client_secret: randomBytes(32).toString('base64url') },
      { source: `198.51.100.${40 + idx}` },
    );
  }
  const recipientLimited = await call(
    '/v1/accounts/email',
    { email: 't.a.r.g.e.t+3@gmail.com', client_secret: randomBytes(32).toString('base64url') },
    { status: 429, source: '198.51.100.44' },
  );
  assert.equal(recipientLimited.value.kind, 'rate_limited');

  // A successful test is historical evidence, even when the same sender later faces restrictions.
  worker = await mail.reconfigure(config => {
    config.email.send_email[0].allowed_destination_addresses = [testAddress.email];
  });
  await call(probe, { email: 'operator2@gmail.com' }, { admin: true, source: '198.51.100.81', status: 503 });
  const restricted = await policy();
  assert.deepEqual(restricted.mail, receipt.mail);
  assert.equal(restricted.registration_mode, 'email');
  assert.ok(restricted.last_mail_failure.at >= receipt.mail.verified_at);
  assert.ok(['delivery_not_allowed', 'rejected'].includes(restricted.last_mail_failure.reason));

  const nonBlocking = [
    ['E_RECIPIENT_NOT_ALLOWED', 'delivery_not_allowed', 400, 'email_delivery_refused'],
    ['E_RECIPIENT_SUPPRESSED', 'address_suppressed', 400, 'email_delivery_refused'],
    ['E_EMAIL_SENDING_NOT_READY', 'not_ready', 503, 'email_delivery_unavailable'],
    ['E_RATE_LIMIT_EXCEEDED', 'rate_limit', 503, 'email_delivery_unavailable'],
    ['E_DAILY_LIMIT_EXCEEDED', 'daily_limit', 503, 'email_delivery_unavailable'],
  ];
  worker = await mail.rejectNextSends([...nonBlocking.map(([code]) => code), null, 'E_RECIPIENT_PLAN_RESTRICTED']);
  const applicant = name => ({ email: name + '@gmail.com', client_secret: randomBytes(32).toString('base64url') });
  for (const [index, [, reason, status, kind]] of nonBlocking.entries()) {
    const refusal = await call('/v1/accounts/email', applicant('limited' + index), { status, source: '198.51.100.' + (89 + index) });
    assert.deepEqual(refusal.value, { kind });
    const state = await policy();
    assert.equal(state.last_mail_failure.reason, reason);
    assert.deepEqual(state.mail, receipt.mail);
  }
  const beforeOutage = applicant('beforeoutage');
  const active = await email(beforeOutage, { source: '198.51.100.94' });
  const restrictedSend = await call('/v1/accounts/email', beforeOutage, { status: 503, source: '198.51.100.95' });
  assert.deepEqual(restrictedSend.value, { kind: 'registration_unavailable' });
  const blocked = await policy();
  assert.equal(blocked.mail.delivery.state, 'blocked');
  assert.equal(blocked.mail.delivery.reason, 'plan');
  assert.equal(blocked.mail.verified_at, receipt.mail.verified_at);
  assert.equal(blocked.registration_mode, 'email');
  const emailSetting = await call('/v1/admin/settings', { registration: 'email' }, { method: 'PATCH', admin: true, status: 400 });
  assert.equal(emailSetting.value.kind, 'public_mail_required');
  const next = applicant('next');
  assert.equal((await register(undefined, undefined, { status: 503, clientSecret: next.client_secret })).kind, 'registration_unavailable');
  const pausedSend = await call('/v1/accounts/email', next, { status: 503, source: '198.51.100.96' });
  assert.deepEqual(pausedSend.value, { kind: 'registration_unavailable' });
  const redeemed = await register(active.challenge.id, active.code, { clientSecret: beforeOutage.client_secret });
  assert.equal(redeemed.profile.email, beforeOutage.email);

  // A working profile delivery cannot restore public registration.
  const profile = { email: 'profile@qq.com' };
  await call('/v1/accounts/profile/email', profile, { bearer: secret, source: '198.51.100.97' });
  await mail.takeCode(profile.email);
  assert.deepEqual((await policy()).mail, blocked.mail);
  const recheck = (await call(probe, { email: 'retest@gmail.com' }, { admin: true, source: '198.51.100.98' })).value;
  const verifiedAgain = await call(probe + '/verify', {
    email: recheck.address, challenge: recheck.challenge.id, code: await mail.takeCode(recheck.address),
  }, { admin: true });
  assert.equal(verifiedAgain.value.mail.delivery.state, 'ready');
  await email(next, { source: '198.51.100.99' });

  worker = await mail.reconfigure(config => {
    config.bindings.EMAIL_FROM = 'new@windshare.test';
    config.email.send_email[0].allowed_sender_addresses = [config.bindings.EMAIL_FROM];
  });
  const rotated = await policy();
  assert.equal(rotated.mail.delivery.state, 'needs_test');
  assert.equal(rotated.last_mail_failure, null);
  const fresh = randomBytes(32).toString('base64url');
  assert.equal((await register(undefined, undefined, { status: 503, clientSecret: fresh })).kind, 'registration_unavailable');

  worker = await mail.reconfigure(() => {});
  const reselected = await policy();
  assert.equal(reselected.mail.delivery.state, 'needs_test');
  assert.equal(reselected.mail.verified_at, verifiedAgain.value.mail.verified_at);

  worker = await mail.rejectNextSends(['E_SENDER_DOMAIN_NOT_CONFIGURED']);
  await call(probe, { email: 'domaincheck@gmail.com' }, { admin: true, source: '198.51.100.101', status: 503 });
  const domainFailure = await policy();
  assert.equal(domainFailure.mail.delivery.reason, 'domain_not_configured');
  assert.equal(domainFailure.last_mail_failure.reason, 'domain_not_configured');

  // A deployment can lose mail configuration while a device still needs to save its registration.
  for (const [reason, change] of [
    ['missing_sender', config => { delete config.bindings.EMAIL_FROM; }],
    ['invalid_sender', config => { config.bindings.EMAIL_FROM = 'invalid'; }],
    ['invalid_binding', config => { delete config.email; config.bindings.EMAIL = 'misconfigured'; }],
    ['invalid_binding', config => { delete config.email; }],
  ]) {
    worker = await mail.reconfigure(change);
    assert.deepEqual((await policy()).mail, { state: 'disabled', reason });
    await call('/v1/admin/settings', { registration: 'email' }, { method: 'PATCH', admin: true, status: 400 });
  }

  const updated = await patchSettings({ daily_bytes: daily_bytes + 1 });
  assert.equal(updated.value.registration_mode, 'email');
  assert.equal(updated.value.settings.daily_bytes, daily_bytes + 1);
  // The first failure after a cold start must survive another Worker restart
  // even if there is no subsequent request in its UTC minute.
  const baseline = (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value.activity;
  const pending = { ...alice, client_secret: randomBytes(32).toString('base64url') };
  assert.equal((await register(undefined, undefined, { status: 503, clientSecret: pending.client_secret })).kind,
    'registration_unavailable');
  worker = await mail.reconfigure(config => { delete config.bindings.EMAIL_FROM; });
  const unavailable = await call('/v1/accounts/email', pending, { status: 503 });
  assert.equal(unavailable.value.kind, 'registration_unavailable');
  const profileChange = await call(
    '/v1/accounts/profile/email', { email: 'different@qq.com' }, { bearer: secret, status: 503 },
  );
  assert.equal(profileChange.value.kind, 'email_delivery_unavailable');
  const retry = await call('/v1/accounts/email', alice, { status: 409 });
  assert.deepEqual(retry.value, { kind: 'registration_issued' });
  const restored = await call('/v1/accounts/ticket', {}, { bearer: secret });
  assert.deepEqual(restored.value.account, completed.account);
  assert.deepEqual(restored.value.credential, completed.credential);
  assert.equal(restored.value.profile.email, alice.email);
  const restarted = (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value;
  assert.equal(restarted.account_count, afterRecovery.account_count + 1);
  assert.equal(restarted.activity.accounts_created, baseline.accounts_created);
  const delta = Object.fromEntries(Object.entries(restarted.activity.total)
    .map(([key, count]) => [key, count - baseline.total[key]]));
  assert.deepEqual(delta, {
    requests: 5, server_errors: 3, rate_limited: 0, challenges: 0, other_4xx: 1,
  });
  assert.deepEqual(await mail.unread(), []);
});
