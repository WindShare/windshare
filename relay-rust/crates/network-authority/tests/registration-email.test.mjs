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
  assert.equal(console.mail.state, 'unverified');
  assert.equal(console.last_mail_failure, null);
  assert.equal(console.settings.registration, 'by_account_count');
  assert.equal(console.registration_mode, 'automatic');
  const secret = randomBytes(32).toString('base64url');
  const otherSecret = randomBytes(32).toString('base64url');
  const thirdSecret = randomBytes(32).toString('base64url');
  const register = async (challenge, solution, { status, source, clientSecret = secret } = {}) =>
    (await call('/v1/accounts', { client_secret: clientSecret, challenge, solution }, { status, source })).value;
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
  assert.equal((await policy()).mail.state, 'unverified');
  assert.deepEqual(await mail.unread(), []);
  worker = await mail.reconfigure(() => {});
  const { address, challenge } = (await call(probe, testAddress, testOptions)).value;
  assert.match(address, /^operator\+ws[0-9a-f]+@gmail\.com$/);
  const proof = { email: address, challenge: challenge.id, code: await mail.takeCode(address) };
  await call(probe + '/verify', { ...proof, code: 'wrong' }, { admin: true, status: 400 });
  assert.equal((await policy()).mail.state, 'unverified');
  const receipt = (await call(probe + '/verify', proof, { admin: true })).value;
  assert.equal(receipt.mail.state, 'verified');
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
  const recoveredCode = await email(
    { email: 'Alice+reinstall@QQ.COM', client_secret: thirdSecret },
    { source: '198.51.100.31' },
  );
  // A policy change must not reinterpret delivery answers as new registrations.
  await patchSettings({ registration: 'automatic' });
  const stale = await register(first.challenge.id, first.code, { clientSecret: thirdSecret, status: 409 });
  assert.deepEqual(stale, { kind: 'registration_changed' });
  const retryCode = await register(recoveredCode.challenge.id, 'typo', { clientSecret: thirdSecret, status: 428 });
  assert.deepEqual(retryCode.challenge, recoveredCode.challenge);
  const recovered = await register(recoveredCode.challenge.id, recoveredCode.code, {
    clientSecret: thirdSecret, source: '198.51.100.31',
  });
  assert.deepEqual(recovered.account, completed.account);
  assert.notDeepEqual(recovered.credential, completed.credential);
  const afterRecovery = (await call('/v1/admin/console', undefined, { method: 'GET', admin: true })).value;
  assert.equal(afterRecovery.account_count, 2);
  await patchSettings({ registration: 'email' });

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
  assert.ok(['recipient', 'rejected'].includes(restricted.last_mail_failure.reason));

  worker = await mail.reconfigure(config => {
    config.bindings.EMAIL_FROM = 'new@windshare.test';
    config.email.send_email[0].allowed_sender_addresses = [config.bindings.EMAIL_FROM];
  });
  const rotated = await policy();
  assert.equal(rotated.mail.state, 'unverified');
  assert.equal(rotated.last_mail_failure, null);
  const fresh = randomBytes(32).toString('base64url');
  assert.equal((await register(undefined, undefined, { status: 503, clientSecret: fresh })).kind, 'registration_unavailable');

  // A deployment can lose mail configuration while a device still needs to save its registration.
  for (const change of [
    config => { delete config.bindings.EMAIL_FROM; },
    config => { config.bindings.EMAIL_FROM = 'invalid'; },
    config => { delete config.email; config.bindings.EMAIL = 'misconfigured'; },
    config => { delete config.email; },
  ]) {
    worker = await mail.reconfigure(change);
    assert.equal((await policy()).mail.state, 'disabled');
    await call('/v1/admin/settings', { registration: 'email' }, { method: 'PATCH', admin: true, status: 400 });
  }

  const updated = await patchSettings({ daily_bytes: daily_bytes + 1 });
  assert.equal(updated.value.registration_mode, 'email');
  assert.equal(updated.value.settings.daily_bytes, daily_bytes + 1);
  const pending = { ...alice, client_secret: randomBytes(32).toString('base64url') };
  assert.equal((await register(undefined, undefined, { status: 503, clientSecret: pending.client_secret })).kind,
    'registration_unavailable');
  const unavailable = await call('/v1/accounts/email', pending, { status: 503 });
  assert.equal(unavailable.value.kind, 'email_delivery_unavailable');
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
  assert.deepEqual(await mail.unread(), []);
});
