import assert from 'node:assert/strict';
import { resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  buildReleaseRecord,
  consoleConfig,
  deploymentConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  isReleaseAlreadyDeployed,
  readDeploymentMode,
  readReleaseRecord,
  RELEASE_BINDING,
  RELAY_ONLY_DEPLOYMENT,
  SOURCE_MAIN,
  SOURCE_RELEASE,
} from './configuration.mjs';

const inputs = {
  accountId: 'a'.repeat(32), workerName: 'private-relay',
  route: { kind: 'custom-domain', hostname: 'relay.example.com', consoleHostname: 'console.relay.example.com', zoneId: 'b'.repeat(32) },
};
const host = {
  main: 'build/index.js', build: { command: 'worker-build --release --locked' },
  durable_objects: { bindings: [{ name: 'SHARES', class_name: 'ShareRelayObject' }] },
  migrations: [{ tag: 'v1', new_sqlite_classes: ['ShareRelayObject'] }],
  workers_dev: true, preview_urls: false,
};

test('deployments include the frontend by default and require an explicit valid mode to omit it', () => {
  assert.equal(readDeploymentMode({}), FULL_DEPLOYMENT);
  assert.equal(readDeploymentMode({ CLOUDFLARE_DEPLOYMENT_MODE: '' }), FULL_DEPLOYMENT);
  for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT]) {
    assert.equal(readDeploymentMode({ CLOUDFLARE_DEPLOYMENT_MODE: mode }), mode);
  }
  for (const mode of ['false', 'relay', 'FULL', ' full ', 'full; echo unexpected']) {
    assert.throws(() => readDeploymentMode({ CLOUDFLARE_DEPLOYMENT_MODE: mode }), /CLOUDFLARE_DEPLOYMENT_MODE/);
    assert.throws(() => deploymentConfig(host, inputs, mode), /CLOUDFLARE_DEPLOYMENT_MODE/);
  }
});

test('generated deployment config preserves build/storage and uses only the chosen route in both modes', () => {
  const original = structuredClone(host);
  for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT]) {
    const custom = deploymentConfig(host, inputs, mode);
    assert.equal(custom.name, inputs.workerName);
    assert.equal(custom.account_id, inputs.accountId);
    assert.deepEqual(custom.routes, [inputs.route.hostname,inputs.route.consoleHostname].map(pattern => ({pattern,zone_id:inputs.route.zoneId,custom_domain:true})));
    assert.equal(custom.workers_dev, false);
    assert.equal(custom.preview_urls, false);
    assert.deepEqual(custom.build, host.build);
    assert.deepEqual(custom.durable_objects, host.durable_objects);
    assert.deepEqual(custom.migrations, host.migrations);
    assert.equal(custom.main, 'entry.mjs');
    const defaultRoute = deploymentConfig(host, { ...inputs, route: { kind: 'workers-dev' } }, mode);
    assert.deepEqual(defaultRoute.routes, []);
    assert.equal(defaultRoute.workers_dev, true);
  }
  assert.deepEqual(host, original);
});

test('full deployments serve the built SPA while reserving relay paths for the Worker', () => {
  const config = deploymentConfig(host, inputs);
  const hostDirectory = fileURLToPath(new URL('../../../relay-rust/crates/relay-cloudflare/', import.meta.url));
  const frontendDirectory = fileURLToPath(new URL('../../../web/dist', import.meta.url));
  assert.equal(resolve(hostDirectory, config.assets.directory), frontendDirectory);
  assert.equal(config.assets.not_found_handling, 'single-page-application');
  assert.equal(config.assets.run_worker_first, true);
  assert.equal(config.assets.binding,'ASSETS');
});

test('relay-only deployments remove frontend assets even when the previous config included them', () => {
  const full = deploymentConfig(host, inputs);
  const relayOnly = deploymentConfig(full, inputs, RELAY_ONLY_DEPLOYMENT);
  assert.equal(Object.hasOwn(relayOnly, 'assets'), false);
  assert.deepEqual(relayOnly.durable_objects, full.durable_objects);
  assert.deepEqual(relayOnly.migrations, full.migrations);
  assert.ok(full.assets);
  assert.deepEqual(deploymentConfig(relayOnly, inputs), full);
});

test('companion console binds the relay Worker service instead of bypassing the edge into AccessObject', () => {
  const config = consoleConfig(
    { ...host, compatibility_date: '2026-10-17' },
    { ...inputs, route: { kind: 'workers-dev' } },
    { consoleEndpoint: 'https://private-relay-console.owner.workers.dev' },
  );
  assert.equal(config.name, 'private-relay-console');
  assert.equal(config.main, 'console-entry.mjs');
  assert.deepEqual(config.services, [{ binding: 'RELAY', service: inputs.workerName }]);
  assert.equal(Object.hasOwn(config, 'durable_objects'), false);
});

test('prebuilt deployment configs strip the Rust build command without mutating the source host config', () => {
  const original = structuredClone(host);
  const full = deploymentConfig(host, inputs, FULL_DEPLOYMENT, undefined, { prebuilt: true });
  const relayOnly = deploymentConfig(host, inputs, RELAY_ONLY_DEPLOYMENT, undefined, { prebuilt: true });
  assert.equal(Object.hasOwn(full, 'build'), false);
  assert.equal(Object.hasOwn(relayOnly, 'build'), false);
  assert.ok(full.assets);
  assert.equal(Object.hasOwn(relayOnly, 'assets'), false);
  assert.deepEqual(host, original);
});

test('release record matching detects already-deployed release versions and mode transitions', () => {
  const record = buildReleaseRecord({
    source: SOURCE_RELEASE,
    version: 'v0.1.10',
    revision: 'a'.repeat(40),
    mode: FULL_DEPLOYMENT,
  });
  const settings = { bindings: [{ name: RELEASE_BINDING, type: 'plain_text', text: JSON.stringify(record) }] };
  assert.deepEqual(readReleaseRecord(settings), record);
  assert.equal(isReleaseAlreadyDeployed(settings, { version: 'v0.1.10', mode: FULL_DEPLOYMENT }), true);
  assert.equal(isReleaseAlreadyDeployed(settings, { version: 'v0.1.11', mode: FULL_DEPLOYMENT }), false);
  assert.equal(isReleaseAlreadyDeployed(settings, { version: 'v0.1.10', mode: RELAY_ONLY_DEPLOYMENT }), false);
  assert.equal(isReleaseAlreadyDeployed(null, { version: 'v0.1.10', mode: FULL_DEPLOYMENT }), false);

  const mainRecord = buildReleaseRecord({ source: SOURCE_MAIN, revision: 'b'.repeat(40), mode: FRONTEND_DEPLOYMENT });
  const mainSettings = { bindings: [{ name: RELEASE_BINDING, type: 'plain_text', text: JSON.stringify(mainRecord) }] };
  assert.equal(isReleaseAlreadyDeployed(mainSettings, { version: 'v0.1.10', mode: FRONTEND_DEPLOYMENT }), false);

  const corruptSettings = { bindings: [{ name: RELEASE_BINDING, type: 'plain_text', text: '{broken' }] };
  assert.equal(readReleaseRecord(corruptSettings), null);
});
