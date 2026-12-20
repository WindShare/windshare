import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import test from 'node:test';
import { startMailWorker } from './local-mail.mjs';

test('the Worker changes email only after the provider accepts delivery and the account verifies its code', async t => {
  // The binding rejects the Gmail resend, leaving the earlier QQ code redeemable.
  const mail = await startMailWorker(t, [
    'alice@qq.com', 'Alice+dup@qq.com', 'student@partner.edu',
  ]);
  const { takeCode, unread } = mail;
  let { worker } = mail;
  const secret = randomBytes(32).toString('base64url');
  const otherSecret = randomBytes(32).toString('base64url');
  async function call(route, body, status = 200, bearer = secret, source = undefined) {
    const headers = { Authorization: 'Bearer ' + bearer, 'Content-Type': 'application/json' };
    if (source) headers['CF-Connecting-IP'] = source;
    const response = await worker.fetch('https://authority.test/v1/accounts' + route, {
      method: 'POST', headers, body: JSON.stringify(body),
    });
    const value = await response.json();
    assert.equal(response.status, status, JSON.stringify(value));
    return value;
  }
  await call('', { intent: 'apply', client_secret: secret });
  await call('', { intent: 'apply', client_secret: otherSecret }, 200, otherSecret);
  const email = 'alice@qq.com';
  const { challenge, address } = await call('/profile/email', { email: 'alice@QQ.COM' });
  assert.equal(address, email);
  assert.ok(Number.isSafeInteger(challenge.delivery_revision) && challenge.delivery_revision > 0);
  const code = await takeCode(email);
  assert.equal((await call('/profile/email', { email: 'alice@gmail.com' }, 503)).kind, 'email_delivery_unavailable');
  assert.equal((await call('/ticket', {})).profile.email, null);
  assert.deepEqual(await unread(), []);
  // The provider accepted a resend, but its acknowledgment arrived too late.
  worker = await mail.timeoutNextSend();
  assert.equal((await call('/profile/email', { email }, 504)).kind, 'email_delivery_timeout');
  await takeCode(email);
  const verified = await call('/profile/email/verify', { email, challenge: challenge.id, code });
  assert.equal(verified.email, email);

  // Another account cannot claim the same canonical mailbox, while EXTRA_EMAIL_DOMAINS works end-to-end.
  const dup = await call('/profile/email', { email: 'Alice+dup@qq.com' }, 200, otherSecret, '198.51.100.20');
  const dupCode = await takeCode(dup.address);
  const taken = await call('/profile/email/verify', {
    email: dup.address, challenge: dup.challenge.id, code: dupCode,
  }, 403, otherSecret, '198.51.100.20');
  assert.equal(taken.kind, 'denied');
  assert.equal(taken.reason, 'email_taken');

  assert.equal((await call('/profile/email', { email: 'user@example.org' }, 400, otherSecret, '198.51.100.21')).kind, 'unsupported_email');
  const partner = await call('/profile/email', { email: 'student@PARTNER.EDU' }, 200, otherSecret, '198.51.100.21');
  const partnerCode = await takeCode(partner.address);
  worker = await mail.rejectNextSends(['E_RECIPIENT_SUPPRESSED']);
  const refused = await call('/profile/email', { email: partner.address }, 400, otherSecret, '198.51.100.21');
  assert.deepEqual(refused, { kind: 'email_delivery_refused' });
  assert.deepEqual(await unread(), []);
  const proof = { email: partner.address, challenge: partner.challenge.id, code: partnerCode };
  const verifyPartner = (status = 200) => call('/profile/email/verify', proof, status, otherSecret);
  const removePartner = () => mail.reconfigure(config => { delete config.bindings.EXTRA_EMAIL_DOMAINS; });

  // Removing support pauses the change without consuming the delivered code.
  worker = await removePartner();
  assert.equal((await verifyPartner(400)).kind, 'unsupported_email');
  worker = await mail.reconfigure(() => {});
  const partnerVerified = await verifyPartner();
  assert.equal(partnerVerified.email, 'student@partner.edu');

  // A lost success response must remain recoverable even after the next deployment.
  worker = await removePartner();
  assert.deepEqual(await verifyPartner(), partnerVerified);
  assert.equal((await call('/profile/email', { email: partner.address }, 400, otherSecret)).kind, 'unsupported_email');
});
