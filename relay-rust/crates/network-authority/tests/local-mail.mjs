import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { TEST_PASSWORD_PEPPER, registrationLimits, resolveTestBuild } from './local-worker.mjs';

const crate = fileURLToPath(new URL('../', import.meta.url));
const { Miniflare, Log, LogLevel, convertV4MiniflareOptions } =
  createRequire(new URL('../../relay-cloudflare/package.json', import.meta.url))('miniflare');

const sender = 'noreply@windshare.test';

export async function startMailWorker(t, allowedRecipients) {
  const keys = await mkdtemp(join(tmpdir(), 'windshare-mail-test-'));
  t.after(() => rm(keys, { recursive: true, force: true }));
  execFileSync('cargo', ['run', '--quiet', '--locked', '--bin', 'network-authority-keys', '--', keys, '1'], { cwd: crate });
  const trust = JSON.parse(await readFile(join(keys, 'trust-1.json'), 'utf8'));
  const build = resolveTestBuild();
  const options = {
    unsafeLocalExplorer: true,
    log: new Log(LogLevel.ERROR),
    workers: [{
      name: 'authority', compatibilityDate: '2026-09-28', modulesRoot: build,
      modules: [{ type: 'ESModule', path: join(build, 'index.js') },
        { type: 'CompiledWasm', path: join(build, 'index_bg.wasm') }],
      bindings: { AUTHORITY_ROOT: trust.root, AUTHORITY_CERTIFICATE: trust.certificate,
        AUTHORITY_SIGNING_SEED: (await readFile(join(keys, 'online-1.seed'), 'utf8')).trim(),
        EMAIL_FROM: sender, EXTRA_EMAIL_DOMAINS: 'partner.edu',
        INITIALIZATION_TOKEN: 'local-initialization-token',
        PASSWORD_PEPPER: TEST_PASSWORD_PEPPER },
      email: { send_email: [{ name: 'EMAIL', allowed_sender_addresses: [sender],
        allowed_destination_addresses: allowedRecipients }] },
      ratelimits: registrationLimits(),
      durableObjects: { AUTHORITY: { className: 'NetworkAuthority', useSQLite: true } },
    }],
  };
  const mf = new Miniflare(convertV4MiniflareOptions(options));
  t.after(() => mf.dispose());

  // Read the emulator's outbox so the actual binding validates the structured message.
  const seen = new Set();
  async function sent(messageId) {
    const url = new URL('/cdn-cgi/local/explorer/api/local/email/sending', await mf.ready);
    if (messageId) url.searchParams.set('email_id', messageId);
    const response = await mf.dispatchFetch(url);
    assert.equal(response.status, 200);
    return (await response.json()).result;
  }
  async function unread() {
    return (await sent()).filter(message => !seen.has(message.messageId));
  }
  async function takeCode(recipient) {
    const messages = await unread();
    assert.equal(messages.length, 1);
    const [{ messageId }] = messages;
    const message = await sent(messageId);
    assert.equal(message.from, sender);
    assert.deepEqual(message.to, [recipient]);
    assert.ok(message.subject);
    const codes = message.text.match(/\b\d{6}\b/g);
    assert.equal(codes?.length, 1);
    seen.add(messageId);
    return codes[0];
  }
  async function reconfigure(change) {
    const config = structuredClone(options.workers[0]);
    change(config);
    await mf.setOptions(convertV4MiniflareOptions({ ...options, workers: [config] }));
    return mf.getWorker('authority');
  }
  // Miniflare cannot model a change to the account's sending plan. Keep the
  // real binding and outbox for every send after the scripted refusals.
  function rejectNextSends(codes) {
    return reconfigure(config => {
      config.modules.unshift({ type: 'ESModule', path: join(build, 'mail-refusals.mjs'), contents: `
        import { NetworkAuthority as Authority } from './index.js';
        export { default } from './index.js';
        export class NetworkAuthority {
          constructor(state, env) {
            const codes = ${JSON.stringify(codes)};
            const binding = { send: async message => {
              const code = codes.shift();
              if (code) throw Object.assign(new Error("Delivery refused"), { code });
              return env.EMAIL.send(message);
            }};
            this.authority = new Authority(state, { ...env, EMAIL: binding });
          }
          fetch(request) { return this.authority.fetch(request); }
        }
      ` });
    });
  }
  // Advance the deadline only after the emulator has accepted the message.
  // Hold the provider result until the Worker has returned its timeout response.
  async function timeoutNextSend() {
    return reconfigure(config => {
      config.modules.unshift({ type: 'ESModule', path: join(build, 'mail-deadline.mjs'), contents: `
        import { NetworkAuthority as Authority } from './index.js';
        export { default } from './index.js';
        export class NetworkAuthority {
          constructor(state, env) {
            const wait = scheduler.wait.bind(scheduler);
            const deadline = Promise.withResolvers();
            const acknowledgment = Promise.withResolvers();
            scheduler.wait = () => deadline.promise;
            const binding = { send: async message => {
              scheduler.wait = wait;
              const result = await env.EMAIL.send(message);
              deadline.resolve();
              await acknowledgment.promise;
              return result;
            }};
            this.release = acknowledgment.resolve;
            this.authority = new Authority(state, { ...env, EMAIL: binding });
          }
          async fetch(request) {
            const response = await this.authority.fetch(request);
            this.release();
            return response;
          }
        }
      ` });
    });
  }
  return { worker: await mf.getWorker('authority'), unread, takeCode, reconfigure, rejectNextSends, timeoutNextSend };
}
