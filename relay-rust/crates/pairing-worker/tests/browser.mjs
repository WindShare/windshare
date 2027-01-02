// Opt-in integration. Both products compile the same ephemeral release. The
// browser never receives the CLI account, probe credential or authority keys.
import assert from 'node:assert/strict';
import { execFile, execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs, promisify } from 'node:util';
import { buildNativeRelay, directBinaryPaths } from '../../../../web/e2e/fixtures/direct-product-binaries.ts';
import { buildProductFrontend, listenProductFrontend } from '../../../../web/e2e/fixtures/product-frontend.ts';
import { buildTestAuthority, derivePasswordVerifier, fixture } from '../../network-authority/tests/local-worker.mjs';
import { config, localPairing } from './local-worker.mjs';

const root = fileURLToPath(new URL('../../../../', import.meta.url));
const crate = fileURLToPath(new URL('../', import.meta.url));
const { values: { live, soak } } = parseArgs({ options: {
  live: { type: 'boolean', default: false }, soak: { type: 'boolean', default: false },
} });
const run = promisify(execFile);
const token = () => randomBytes(32).toString('base64url');

async function openRegistration(worker) {
  const origin = 'https://localhost';
  const post = async (path, body, session) => {
    const response = await worker.fetch(origin + '/v1/admin/' + path, {
      method: session ? 'PATCH' : 'POST', body: JSON.stringify(body),
      headers: { Origin: origin, 'Content-Type': 'application/json', ...session },
    });
    assert.equal(response.status, 200, 'Authority ' + path);
    return response;
  };
  const username = 'pickup-operator';
  const operator = { username, password_verifier: derivePasswordVerifier('admin', username, token()) };
  await post('initialize', { ...operator, token: 'local-initialization-token' });
  const login = await post('login', operator);
  await post('settings', { registration: 'automatic' }, {
    Cookie: login.headers.get('set-cookie').split(';')[0], 'X-CSRF-Token': (await login.json()).csrf,
  });
}

async function signIn(binary, directory, env) {
  const password = token();
  const registration = join(directory, 'registration.json');
  async function account(action, file, ...args) {
    const pending = run(binary, ['account', action, ...args], {
      cwd: directory, windowsHide: true, env: { ...env, WINDSHARE_CONFIG_FILE: file },
    });
    pending.child.stdin.end(args.length ? password + '\n' : '');
    await pending.catch(() => { throw new Error('CLI account ' + action + ' failed'); });
  }
  await account('register', registration);
  await account('password', registration, 'pickup-user', '--password-stdin');
  await account('login', env.WINDSHARE_CONFIG_FILE, 'pickup-user', '--password-stdin');
}

async function startPairing(scope, bindings, directory) {
  const secrets = { PICKUP_PROBE_SECRET: token() };
  const probe = join(directory, 'probe.json');
  await writeFile(probe, JSON.stringify(secrets), { mode: 0o600 });
  if (!live) {
    const worker = localPairing(scope, {
      bindings: { ...bindings, ...secrets },
      entry: ['pairing-worker/tests/pickup-entry.mjs', 'pairing-cloudflare/tests/probe.mjs'],
    });
    return { endpoint: (await worker.ready).origin, probe };
  }
  // The production Worker disables preview URLs. Give the probe a disposable
  // workers.dev origin, without inheriting zones, production routes or bindings.
  const name = 'windshare-pickup-' + randomBytes(10).toString('hex');
  const receipt = join(directory, 'deployment.ndjson');
  const manifest = join(directory, 'wrangler.json');
  await writeFile(manifest, JSON.stringify({
    name, main: join(crate, 'tests/pickup-entry.mjs'), workers_dev: true, preview_urls: false,
    compatibility_date: config.compatibility_date, migrations: config.migrations,
    durable_objects: config.durable_objects, ratelimits: config.previews.ratelimits, vars: bindings,
  }));
  const wrangler = (...args) => run(process.execPath, [
    'node_modules/wrangler/bin/wrangler.js', ...args, '--config', manifest,
  ], { cwd: crate, windowsHide: true, timeout: 120_000,
    env: { ...process.env, WRANGLER_OUTPUT_FILE_PATH: receipt } });
  console.info(JSON.stringify({ event: 'pickup_deploy', name }));
  scope.after(async () => {
    await wrangler('delete', '--force');
    console.info(JSON.stringify({ event: 'pickup_deleted', name }));
  });
  await wrangler('deploy', '--secrets-file', probe);
  const rows = (await readFile(receipt, 'utf8')).trim().split('\n').map(line => JSON.parse(line));
  const deployed = rows.find(row => row.type === 'deploy' && row.worker_name === name);
  assert.equal(deployed?.targets?.length, 1, 'Expected one disposable pairing endpoint');
  const endpoint = new URL(deployed.targets[0]);
  assert.equal(endpoint.protocol, 'https:');
  assert.ok(endpoint.hostname.startsWith(name + '.') && endpoint.hostname.endsWith('.workers.dev'));
  return { endpoint: endpoint.origin, probe };
}

async function runScenario() {
  process.env.AUTHORITY_TEST_BUILD = buildTestAuthority();
  await using resources = new AsyncDisposableStack();
  const scope = { after: callback => resources.defer(callback) };
  const directory = await mkdtemp(join(tmpdir(), 'windshare-official-pickup-'));
  scope.after(() => rm(directory, { recursive: true, force: true }));
  const { wind, relay } = directBinaryPaths(directory);
  await buildNativeRelay(relay);
  const dist = join(directory, 'dist');
  const listen = async () => {
    const frontend = await listenProductFrontend(dist);
    scope.after(() => frontend.close());
    return frontend.url;
  };
  const primary = await listen();
  const backup = await listen();
  let issued = 0;
  const authority = await fixture(scope, {}, {
    handleStructuredLogs: ({ message }) => {
      if (message.includes('"account_pairing_ticket_issued"')) issued++;
    },
  });
  await openRegistration(authority.worker);
  const { endpoint, probe } = await startPairing(scope, {
    AUTHORITY_ROOT: authority.trust.root, ALLOWED_ORIGINS: [primary, backup].join(','),
  }, directory);
  const release = join(directory, 'release.json');
  const overlay = join(directory, 'overlay.json');
  await writeFile(release, JSON.stringify({
    network: 'pickup-test', roots: [], mirrors: [], snapshot: null,
    link_host: primary, backup_entry: backup, pairing_url: endpoint + '/v1/pairing',
    authority: { url: (await authority.mf.ready).origin, root: authority.trust.root },
  }));
  await writeFile(overlay, JSON.stringify({ Replace: { [join(root, 'deploy/network/release.json')]: release } }));
  await buildProductFrontend(dist, release);
  // Match the actual chunk, even if Vite changes its name. A dormant Worker
  // alone cannot prove that an ordinary visit avoided the pickup runtime.
  const manifest = JSON.parse(await readFile(join(dist, '.vite/manifest.json'), 'utf8'));
  const client = manifest['src/application/pickup/client.ts'];
  assert.equal(client?.isDynamicEntry, true, 'Pickup client must remain lazy');
  execFileSync('go', ['build', '-overlay', overlay, '-o', wind, './cmd/wind'], { cwd: root });
  const env = Object.fromEntries(Object.entries(process.env)
    .filter(([name]) => !/^(CLOUDFLARE_|CF_|WINDSHARE_|PICKUP_PROBE_)/i.test(name)));
  env.WINDSHARE_CONFIG_FILE = join(directory, 'account.json');
  await writeFile(env.WINDSHARE_CONFIG_FILE, '{"profiles":[]}', { mode: 0o600 });
  await signIn(wind, directory, env);
  console.info(JSON.stringify({ event: 'pickup_signed_in', live, soak }));
  assert.equal(issued, 0, 'Login must not prefetch a pairing ticket');
  const ingress = await run(process.execPath, ['scripts/deploy/network/verify-pairing.mjs', release], { cwd: root, env });
  process.stdout.write(ingress.stdout);
  const scenario = run(process.execPath, [
    'web/node_modules/@playwright/test/cli.js', 'test', '--config', 'web/playwright.pickup.config.ts',
    '--output', join(directory, 'browser'),
  ], {
    cwd: root, windowsHide: true,
    env: { ...env, CI: 'true', WINDSHARE_PICKUP_CLI: wind, WINDSHARE_PICKUP_NATIVE: relay,
      WINDSHARE_PICKUP_RELEASE: release, WINDSHARE_PICKUP_CLIENT: '/' + client.file,
      WINDSHARE_PICKUP_PROBE_FILE: probe, WINDSHARE_PICKUP_SOAK: String(soak) },
  });
  scenario.child.stdout.pipe(process.stdout);
  scenario.child.stderr.pipe(process.stderr);
  await scenario.catch(() => { throw new Error('Pickup browser scenario failed'); });
  assert.ok(issued > 0, 'Missing account pairing authorization');
  console.info(JSON.stringify({ event: 'official_pickup_passed', live, soak, issued }));
}

await runScenario();
