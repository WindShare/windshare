import assert from 'node:assert/strict';
import { resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  ARTIFACT_BUILD,
  AUTO_DEPLOY_MAIN_GUARD_REASON,
  consoleConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  MAIN_SOURCE,
  PREBUILT_BUILD,
  readDeploymentMode,
  RELAY_ONLY_DEPLOYMENT,
  relayConfig,
  RELEASE_SOURCE,
  resolveDeploymentMetadata,
  SOURCE_BUILD,
  validateDeploymentInputs,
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
    assert.throws(() => relayConfig(host, inputs, mode), /CLOUDFLARE_DEPLOYMENT_MODE/);
  }
  assert.throws(() => relayConfig(host, inputs, FRONTEND_DEPLOYMENT), /frontendConfig/);
});

test('generated deployment config preserves build/storage and uses only the chosen route in both modes', () => {
  const original = structuredClone(host);
  for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT]) {
    const custom = relayConfig(host, inputs, mode);
    assert.equal(custom.name, inputs.workerName);
    assert.equal(custom.account_id, inputs.accountId);
    assert.deepEqual(custom.routes, [inputs.route.hostname,inputs.route.consoleHostname].map(pattern => ({pattern,zone_id:inputs.route.zoneId,custom_domain:true})));
    assert.equal(custom.workers_dev, false);
    assert.equal(custom.preview_urls, false);
    assert.deepEqual(custom.build, host.build);
    assert.deepEqual(custom.durable_objects, host.durable_objects);
    assert.deepEqual(custom.migrations, host.migrations);
    assert.equal(custom.main, 'entry.mjs');
    const defaultRoute = relayConfig(host, { ...inputs, route: { kind: 'workers-dev' } }, mode);
    assert.deepEqual(defaultRoute.routes, []);
    assert.equal(defaultRoute.workers_dev, true);
  }
  assert.deepEqual(host, original);
});

test('full deployments serve the built SPA while reserving relay paths for the Worker', () => {
  const config = relayConfig(host, inputs);
  const hostDirectory = fileURLToPath(new URL('../../../relay-rust/crates/relay-cloudflare/', import.meta.url));
  const frontendDirectory = fileURLToPath(new URL('../../../web/dist', import.meta.url));
  assert.equal(resolve(hostDirectory, config.assets.directory), frontendDirectory);
  assert.equal(config.assets.not_found_handling, 'single-page-application');
  assert.equal(config.assets.run_worker_first, true);
  assert.equal(config.assets.binding,'ASSETS');
});

test('relay-only deployments remove frontend assets even when the previous config included them', () => {
  const full = relayConfig(host, inputs);
  const relayOnly = relayConfig(full, inputs, RELAY_ONLY_DEPLOYMENT);
  assert.equal(Object.hasOwn(relayOnly, 'assets'), false);
  assert.deepEqual(relayOnly.durable_objects, full.durable_objects);
  assert.deepEqual(relayOnly.migrations, full.migrations);
  assert.ok(full.assets);
  assert.deepEqual(relayConfig(relayOnly, inputs), full);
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

test('prebuilt deployment configs strip the Rust build command and accept passive bundle entry paths', () => {
  const original = structuredClone(host);
  const full = relayConfig(host, inputs, FULL_DEPLOYMENT, undefined, {
    prebuilt: true,
    main: '/bundle/relay/entry.mjs',
    assetsDirectory: '/bundle/web/dist',
  });
  const relayOnly = relayConfig(host, inputs, RELAY_ONLY_DEPLOYMENT, undefined, {
    prebuilt: true,
    main: '/bundle/relay/entry.mjs',
  });
  const consoleWorker = consoleConfig(
    { ...host, compatibility_date: '2026-10-17' },
    { ...inputs, route: { kind: 'workers-dev' } },
    { consoleEndpoint: 'https://private-relay-console.owner.workers.dev' },
    { main: '/bundle/relay/console-entry.mjs' },
  );
  const frontendWorker = frontendConfig(inputs, '/bundle/web/dist', { main: '/bundle/frontend/frontend-entry.mjs' });
  assert.equal(Object.hasOwn(full, 'build'), false);
  assert.equal(full.main, '/bundle/relay/entry.mjs');
  assert.equal(full.assets.directory, '/bundle/web/dist');
  assert.equal(Object.hasOwn(relayOnly, 'build'), false);
  assert.equal(relayOnly.main, '/bundle/relay/entry.mjs');
  assert.equal(Object.hasOwn(relayOnly, 'assets'), false);
  assert.equal(consoleWorker.main, '/bundle/relay/console-entry.mjs');
  assert.equal(frontendWorker.main, '/bundle/frontend/frontend-entry.mjs');
  assert.equal(frontendWorker.assets.directory, '/bundle/web/dist');
  assert.deepEqual(host, original);
});

test('deployment metadata classifies prebuilt bundles, external frontend artifacts, and source builds accurately', () => {
  const bundleSha = '1'.repeat(40);
  const commitSha = '2'.repeat(40);
  const workflowSha = '3'.repeat(40);

  assert.deepEqual(
    resolveDeploymentMetadata({
      mode: FULL_DEPLOYMENT,
      manifest: { version: 'v0.1.10', revision: bundleSha },
      env: { GITHUB_SHA: workflowSha },
    }),
    { build: PREBUILT_BUILD, version: 'v0.1.10', revision: bundleSha, webArtifact: '' },
  );

  // Official frontend release deploys a prebuilt artifact with explicit release metadata.
  assert.deepEqual(
    resolveDeploymentMetadata({
      mode: FRONTEND_DEPLOYMENT,
      env: {
        WINDSHARE_WEB_ARTIFACT: ' official/web ',
        WINDSHARE_RELEASE_VERSION: 'v0.1.10',
        WIND_BUILD_REVISION: commitSha,
        GITHUB_SHA: workflowSha,
      },
    }),
    { build: ARTIFACT_BUILD, version: 'v0.1.10', revision: commitSha, webArtifact: 'official/web' },
  );

  // Ad-hoc external frontend artifact without a release tag still classifies as artifact.
  assert.deepEqual(
    resolveDeploymentMetadata({
      mode: FRONTEND_DEPLOYMENT,
      env: { WINDSHARE_WEB_ARTIFACT: 'dist', WIND_BUILD_REVISION: '   ', GITHUB_SHA: workflowSha },
    }),
    { build: ARTIFACT_BUILD, version: null, revision: workflowSha, webArtifact: 'dist' },
  );

  // Local or branch source builds are never labeled as the main branch.
  for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT]) {
    assert.deepEqual(
      resolveDeploymentMetadata({ mode, env: {} }),
      { build: SOURCE_BUILD, version: null, revision: null, webArtifact: '' },
    );
  }
  assert.deepEqual(
    resolveDeploymentMetadata({ mode: FULL_DEPLOYMENT, env: { WINDSHARE_WEB_ARTIFACT: 'ignored-outside-frontend' } }),
    { build: SOURCE_BUILD, version: null, revision: null, webArtifact: '' },
  );

  assert.throws(
    () => resolveDeploymentMetadata({
      mode: FRONTEND_DEPLOYMENT,
      manifest: { version: 'v0.1.10', revision: bundleSha },
      env: { WINDSHARE_WEB_ARTIFACT: 'official/web' },
    }),
    /Cannot combine/,
  );
  assert.throws(
    () => resolveDeploymentMetadata({
      mode: FRONTEND_DEPLOYMENT,
      env: { WINDSHARE_RELEASE_VERSION: 'main' },
    }),
    /Invalid release version/,
  );
  assert.throws(
    () => resolveDeploymentMetadata({
      mode: FULL_DEPLOYMENT,
      manifest: { version: 'v0.1.10', revision: bundleSha },
      env: { WINDSHARE_RELEASE_VERSION: 'v0.1.11' },
    }),
    /does not match bundle version/,
  );
});

test('validateDeploymentInputs enforces mode, TURN, token, and source-specific version rules', () => {
  const baseEnv = {
    CLOUDFLARE_API_TOKEN: 'cf-token-value',
    CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'my-relay',
    WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
  };
  const full = validateDeploymentInputs({ ...baseEnv, INPUT_VERSION: 'ignored-without-source' });
  assert.equal(full.mode, FULL_DEPLOYMENT);
  assert.equal(full.turnEnabled, true);
  assert.equal(full.requestedVersion, null);

  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: RELAY_ONLY_DEPLOYMENT }).mode,
    RELAY_ONLY_DEPLOYMENT,
  );
  const frontend = validateDeploymentInputs({
    CLOUDFLARE_API_TOKEN: 'cf-token',
    CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'fe',
    CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT,
  });
  assert.equal(frontend.mode, FRONTEND_DEPLOYMENT);
  assert.equal(frontend.turnEnabled, false);

  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_API_TOKEN: '' }), /CLOUDFLARE_API_TOKEN/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: 'invalid' }), /CLOUDFLARE_DEPLOYMENT_MODE/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_TURN_ENABLED: 'maybe' }), /CLOUDFLARE_TURN_ENABLED/);
  assert.throws(() => validateDeploymentInputs(baseEnv, { source: 'staging' }), /Invalid deployment source/);

  assert.equal(validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, inputVersion: '' }).mode, FULL_DEPLOYMENT);
  assert.equal(validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, inputVersion: '   ' }).requestedVersion, null);
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, inputVersion: 'v0.1.10' }),
    /only supported when source is release/,
  );
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, inputVersion: ' v0.1.10 ' }),
    /only supported when source is release/,
  );

  assert.equal(validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, inputVersion: '' }).requestedVersion, null);
  assert.equal(validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, inputVersion: '   ' }).requestedVersion, null);
  assert.equal(
    validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, inputVersion: ' v0.1.10 ' }).requestedVersion,
    'v0.1.10',
  );
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, inputVersion: 'v01.0.0' }),
    /Invalid release version/,
  );

  // Guard unpinned manual release deploys when CLOUDFLARE_AUTO_DEPLOY_MAIN=true,
  // while keeping explicit version pins, source=main, and non-true settings allowed.
  for (const emptyVersion of ['', '   ']) {
    assert.throws(
      () => validateDeploymentInputs(
        { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
        { source: RELEASE_SOURCE, inputVersion: emptyVersion },
      ),
      error => error instanceof Error &&
        error.reason === AUTO_DEPLOY_MAIN_GUARD_REASON &&
        /CLOUDFLARE_AUTO_DEPLOY_MAIN=true/.test(error.message) &&
        /source=main/.test(error.message),
    );
  }
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: RELEASE_SOURCE, inputVersion: 'v0.1.10' },
    ).requestedVersion,
    'v0.1.10',
  );
  assert.throws(
    () => validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: RELEASE_SOURCE, inputVersion: 'v01.0.0' },
    ),
    /Invalid release version/,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: MAIN_SOURCE, inputVersion: '' },
    ).mode,
    FULL_DEPLOYMENT,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'false' },
      { source: RELEASE_SOURCE, inputVersion: '' },
    ).requestedVersion,
    null,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
    ).mode,
    FULL_DEPLOYMENT,
  );
});
