import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, posix, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';
import {
  BUNDLE_ENTRYPOINT_SCRIPT,
  BUNDLE_FORMAT,
  BUNDLE_HOST_FILES,
  BUNDLE_HOST_LOCKFILE,
  BUNDLE_MANIFEST_FILE,
  BUNDLE_RUNTIME_SCRIPTS,
  BUNDLE_VERSION_FILE,
  BUNDLE_WASM_REQUIRED_FILES,
  extractVerifiedBundle,
  HOST_DIR_RELATIVE,
  readBundleManifest,
  SCRIPT_DIR_RELATIVE,
  sha256File,
  supportsGnuTar,
  validateTarListing,
  verifyBundleEntrypoints,
  verifyPrebuiltArtifacts,
  WEB_DIST_RELATIVE,
} from './bundle.mjs';
import { isolatedChildEnv } from './child-env.mjs';
import { packageCloudflareBundle } from './package.mjs';
import { createDeploymentState } from '../deployment.mjs';
import { validateDeploymentInputs } from '../preflight.mjs';
import { releaseMessage } from '../publication.mjs';
import { ARTIFACT_BUILD, FRONTEND_DEPLOYMENT, FULL_DEPLOYMENT, PREBUILT_BUILD, RELAY_ONLY_DEPLOYMENT, SOURCE_BUILD } from '../configuration.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../../..');
const runScript = join(repositoryRoot, BUNDLE_ENTRYPOINT_SCRIPT);
const bundlePackageScript = join(repositoryRoot, 'scripts/deploy/cloudflare/release/package.mjs');
const validCommit = '0123456789abcdef0123456789abcdef01234567';

async function createSyntheticRepo(baseDir) {
  const scriptDst = join(baseDir, SCRIPT_DIR_RELATIVE);
  const hostDst = join(baseDir, HOST_DIR_RELATIVE);
  const buildDst = join(hostDst, 'build');
  const webDst = join(baseDir, WEB_DIST_RELATIVE);
  await mkdir(scriptDst, { recursive: true });
  await mkdir(join(buildDst, 'worker'), { recursive: true });
  await mkdir(join(webDst, 'assets'), { recursive: true });
  await mkdir(join(webDst, '.well-known'), { recursive: true });

  for (const file of BUNDLE_RUNTIME_SCRIPTS) {
    const dst = join(scriptDst, file);
    await mkdir(dirname(dst), { recursive: true });
    await cp(join(repositoryRoot, SCRIPT_DIR_RELATIVE, file), dst);
  }
  for (const file of BUNDLE_HOST_FILES) {
    await cp(join(repositoryRoot, file), join(baseDir, file));
  }
  await writeFile(join(buildDst, '.gitignore'), '*\n', 'utf8');
  await writeFile(join(buildDst, 'index.js'), 'export default class {}\n', 'utf8');
  await writeFile(join(buildDst, 'index_bg.wasm'), Buffer.from([0x00, 0x61, 0x73, 0x6d]), 'binary');
  await writeFile(join(buildDst, 'package.json'), '{"type":"module"}\n', 'utf8');
  await writeFile(join(buildDst, 'worker/shim.mjs'), 'export * from "../index.js";\n', 'utf8');
  await writeFile(join(webDst, 'index.html'), '<!doctype html><script src="/assets/app.js"></script>\n', 'utf8');
  await writeFile(join(webDst, 'assets/app.js'), 'console.log("ok");\n', 'utf8');
  await writeFile(join(webDst, '.well-known/windshare-network'), '{"payload":"x"}\n', 'utf8');
}

test('a TURN preflight can hand publication back to the workflow before any writes', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-release-apply-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  await createSyntheticRepo(dir);
  const version = 'v1.0.0';
  await writeFile(join(dir, BUNDLE_MANIFEST_FILE), JSON.stringify({ format: BUNDLE_FORMAT, version, revision: validCommit }));
  await writeFile(join(dir, BUNDLE_VERSION_FILE), `${version}\n${validCommit}\n`);
  const env = isolatedChildEnv({
    GITHUB_EVENT_NAME: 'push', GITHUB_OUTPUT: join(dir, 'outputs'), WINDSHARE_BUNDLE_SHA256: 'b'.repeat(64),
    CLOUDFLARE_API_TOKEN: 'test-token', CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'relay', WINDSHARE_OWNER_PASSWORD: 'test-owner-password',
  });
  const deployment = validateDeploymentInputs(env);
  env.TEST_MESSAGE = releaseMessage({
    ...deployment, version, bundleSha256: env.WINDSHARE_BUNDLE_SHA256, apiToken: env.CLOUDFLARE_API_TOKEN,
  });
  env.TEST_STATE = JSON.stringify(createDeploymentState(
    deployment.inputs, 'test-id', 'https://relay.owner.workers.dev', 'https://relay-console.owner.workers.dev',
  ));
  const mock = join(dir, 'control-plane.mjs');
  await writeFile(mock, `
    const record = { name: 'WINDSHARE_DEPLOYMENT', type: 'plain_text', text: process.env.TEST_STATE };
    const relay = [record, { name: 'OWNER_PASSWORD', type: 'secret_text' },
      { name: 'SHARES', type: 'durable_object_namespace', class_name: 'ShareRelayObject', namespace_id: 'c'.repeat(32) },
      { name: 'ACCESS', type: 'durable_object_namespace', class_name: 'AccessObject', namespace_id: 'd'.repeat(32) },
      { name: 'PAIRING', type: 'durable_object_namespace', class_name: 'PairingObject', namespace_id: 'e'.repeat(32) }];
    const companion = [record, { name: 'RELAY', type: 'service', service: 'relay' }];
    const scenario = process.env.SCENARIO;
    if (scenario === 'healthy') relay.push({ name: 'TURN_KEY', type: 'secret_text' });
    const ok = result => Response.json({ success: true, result });
    globalThis.fetch = async (url, { method }) => {
      if (method !== 'GET') console.log('write:' + method + ':' + url.split('/').at(-1));
      const consoleWorker = url.includes('/relay-console/');
      if (url.endsWith('/settings')) {
        if (consoleWorker && scenario === 'missing-console') {
          return Response.json({ success: false, errors: [{ code: 10007 }] }, { status: 404 });
        }
        return ok({ bindings: consoleWorker ? companion : relay });
      }
      if (url.endsWith('/deployments')) return ok({ deployments: [{ versions: [{ version_id: 'v', percentage: 100 }] }] });
      if (url.endsWith('/versions/v')) return ok({ annotations: { 'workers/message': scenario === 'old' ? 'old' : process.env.TEST_MESSAGE } });
      if (url.endsWith('/workers/subdomain')) return ok({ subdomain: 'owner' });
      if (url.endsWith('/subdomain')) return ok({ enabled: true, previews_enabled: false });
      if (url.endsWith('/turn_keys')) return ok(method === 'GET' ? [] : { uid: 'id', secret: 'test' });
      if (url.endsWith('/secrets')) return ok({});
      throw new Error('Unexpected request ' + url);
    };
  `);
  async function run(scenario, ...flags) {
    await writeFile(env.GITHUB_OUTPUT, '');
    const result = spawnSync(process.execPath, ['--import', pathToFileURL(mock).href, join(dir, BUNDLE_ENTRYPOINT_SCRIPT), ...flags], {
      env: { ...env, SCENARIO: scenario }, encoding: 'utf8', windowsHide: true,
    });
    assert.equal(result.status, 0, result.stderr);
    const outputs = (await readFile(env.GITHUB_OUTPUT, 'utf8')).trim().split('\n');
    const { operation, execution } = Object.fromEntries(outputs.filter(Boolean).map(line => line.split('=')));
    const writes = result.stdout.split(/\r?\n/).filter(line => line.startsWith('write:'));
    return { operation, execution, writes };
  }
  const turn = { operation: 'reconcile-turn', execution: 'api-only', writes: [] };
  assert.deepEqual(await run('turn', '--validate'), turn);
  assert.deepEqual(await run('missing-console', '--api-only'), { operation: 'repair-console', execution: 'wrangler', writes: [] });
  assert.deepEqual(await run('old', '--api-only'), { operation: 'publish', execution: 'wrangler', writes: [] });
  assert.deepEqual(await run('turn', '--api-only'), { ...turn, writes: ['write:POST:turn_keys', 'write:PUT:secrets'] });
  assert.deepEqual(await run('healthy', '--validate'), { operation: 'unchanged', execution: 'none', writes: [] });
  // Recovery during installation must cancel the upload even on the full apply path.
  assert.deepEqual((await run('healthy')).writes, []);
});

test('validateTarListing enforces archive safety without hardcoding inner bundle filenames', () => {
  assert.equal(BUNDLE_MANIFEST_FILE, 'cloudflare-bundle-manifest.json');
  const root = 'windshare-cloudflare-v0.1.10';
  const validNames = [
    `${root}/`,
    `${root}/VERSION`,
    `${root}/${BUNDLE_MANIFEST_FILE}`,
    `${root}/scripts/deploy/cloudflare/run.mjs`,
    `${root}/scripts/deploy/cloudflare/future-helper.mjs`,
    `${root}/relay-rust/crates/relay-cloudflare/wrangler.toml`,
    `${root}/relay-rust/crates/relay-cloudflare/package.json`,
    `${root}/relay-rust/crates/relay-cloudflare/package-lock.json`,
    `${root}/relay-rust/crates/relay-cloudflare/build/index.js`,
    `${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  const validVerbose = [
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/VERSION`,
    `-rw-r--r-- 0/0 120 2026-01-01 00:00 ${root}/${BUNDLE_MANIFEST_FILE}`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/scripts/deploy/cloudflare/run.mjs`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/scripts/deploy/cloudflare/future-helper.mjs`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay-rust/crates/relay-cloudflare/wrangler.toml`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay-rust/crates/relay-cloudflare/package.json`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay-rust/crates/relay-cloudflare/package-lock.json`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay-rust/crates/relay-cloudflare/build/index.js`,
    `-rw-r--r-- 0/0 16 2026-01-01 00:00 ${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  assert.equal(validateTarListing(validNames, validVerbose, root).length, 10);

  const rejected = [
    ['empty archive', '', ''],
    ['symlink entry', `${root}/relay-rust/link`, `lrwxrwxrwx 0/0 0 2026-01-01 00:00 ${root}/relay-rust/link -> /etc/passwd`],
    ['hardlink entry', `${root}/relay-rust/hard`, `hrw-r--r-- 0/0 0 2026-01-01 00:00 ${root}/relay-rust/hard link to ${root}/VERSION`],
    ['absolute path', '/etc/passwd', '-rw-r--r-- 0/0 10 2026-01-01 00:00 /etc/passwd'],
    ['parent traversal', `${root}/../escape`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/../escape`],
    ['backslash path', `${root}\\evil`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}\\evil`],
    ['wrong top-level root', 'other-v0.1.10/VERSION', '-rw-r--r-- 0/0 10 2026-01-01 00:00 other-v0.1.10/VERSION'],
    ['non-directory root', `${root}`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}`],
    ['line count mismatch', `${root}/VERSION\n${root}/${BUNDLE_MANIFEST_FILE}`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/VERSION`],
    ['node_modules smuggled', `${root}/relay-rust/crates/relay-cloudflare/node_modules/evil/index.js`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/relay-rust/crates/relay-cloudflare/node_modules/evil/index.js`],
  ];
  for (const [label, names, verbose] of rejected) {
    assert.throws(() => validateTarListing(names, verbose, root), label);
  }
});

test('packageCloudflareBundle and extractVerifiedBundle round-trip self-contained bundles and validate via bundle run.mjs', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-bundle-test-'));
  try {
    const repoDir = join(workDir, 'repo');
    const outDir = join(workDir, 'out');
    const extractDir = join(workDir, 'extract');
    await createSyntheticRepo(repoDir);

    const packaged = await packageCloudflareBundle({
      repositoryRoot: repoDir,
      outDir,
      version: 'v0.1.10',
      commitSha: validCommit,
    });
    assert.equal(packaged.archiveName, 'windshare-cloudflare-v0.1.10.tar.gz');
    assert.match(packaged.sha256, /^[0-9a-f]{64}$/);
    const sums = await readFile(packaged.checksumsPath, 'utf8');
    assert.equal(sums, `${packaged.sha256}  windshare-cloudflare-v0.1.10.tar.gz\n`);

    if (supportsGnuTar()) {
      const repacked = await packageCloudflareBundle({
        repositoryRoot: repoDir,
        outDir: join(workDir, 'out-repacked'),
        version: 'v0.1.10',
        commitSha: validCommit,
      });
      assert.equal(repacked.sha256, packaged.sha256, 'GNU tar + GZIP=-n should produce byte-identical archives');
    }

    const cliVerify = spawnSync(
      process.execPath,
      [bundlePackageScript, 'verify', '--archive', packaged.archivePath, '--version', 'v0.1.10', '--commit', validCommit],
      { encoding: 'utf8', windowsHide: true, env: isolatedChildEnv() },
    );
    assert.equal(cliVerify.status, 0, `package.mjs verify failed: ${cliVerify.stderr}`);
    const verifyPayload = JSON.parse(cliVerify.stdout);
    assert.equal(verifyPayload.event, 'cloudflare_bundle_verified');
    assert.match(verifyPayload.lockSha256, /^[0-9a-f]{64}$/);

    const badCommand = spawnSync(process.execPath, [bundlePackageScript, 'unknown'], {
      encoding: 'utf8',
      windowsHide: true,
      env: isolatedChildEnv(),
    });
    assert.equal(badCommand.status, 1);
    assert.match(badCommand.stderr, /Usage: package\.mjs/);

    const missingOut = spawnSync(
      process.execPath,
      [bundlePackageScript, 'package', '--version', 'v0.1.10', '--commit', validCommit],
      { encoding: 'utf8', windowsHide: true, env: isolatedChildEnv() },
    );
    assert.equal(missingOut.status, 1);
    assert.match(missingOut.stderr, /Missing required --out/);

    const { bundleDir, manifest, lockSha256 } = await extractVerifiedBundle({
      archivePath: packaged.archivePath,
      expectedVersion: 'v0.1.10',
      expectedRevision: validCommit,
      destinationDir: extractDir,
    });
    assert.deepEqual(manifest, {
      format: BUNDLE_FORMAT,
      version: 'v0.1.10',
      revision: validCommit,
    });
    const expectedLockSha = await sha256File(join(repoDir, BUNDLE_HOST_LOCKFILE));
    assert.equal(lockSha256, expectedLockSha);
    assert.equal(verifyPayload.lockSha256, expectedLockSha);

    const bundleRunScript = join(bundleDir, BUNDLE_ENTRYPOINT_SCRIPT);
    const bundleHostDir = join(bundleDir, HOST_DIR_RELATIVE);
    const bundleWebDistDir = join(bundleDir, WEB_DIST_RELATIVE);

    // Self-contained bundle ships runtime scripts and lockfile, but omits packaging/fetch/test files.
    await verifyBundleEntrypoints(bundleDir);
    await assert.rejects(readFile(join(bundleDir, SCRIPT_DIR_RELATIVE, 'smoke.mjs')));
    await assert.rejects(readFile(join(bundleDir, SCRIPT_DIR_RELATIVE, 'release/package.mjs')));
    await assert.rejects(readFile(join(bundleDir, SCRIPT_DIR_RELATIVE, 'release/fetch.mjs')));
    await assert.rejects(readFile(join(bundleDir, SCRIPT_DIR_RELATIVE, 'release/child-env.mjs')));
    // .gitignore inside build/ is excluded while dotfiles inside web/dist/ (.well-known) are preserved.
    await assert.rejects(readFile(join(bundleHostDir, 'build/.gitignore')));
    assert.equal(await readFile(join(bundleWebDistDir, '.well-known/windshare-network'), 'utf8'), '{"payload":"x"}\n');

    await verifyPrebuiltArtifacts(bundleDir);
    await verifyPrebuiltArtifacts(bundleDir, FULL_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, RELAY_ONLY_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, FRONTEND_DEPLOYMENT);

    const validateBaseEnv = isolatedChildEnv({
      CLOUDFLARE_API_TOKEN: 'cf-token-value',
      CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
      CLOUDFLARE_WORKER_NAME: 'bundle-validate',
      WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
    });

    // Source checkout without the namespaced bundle manifest returns null and
    // stays in source mode even when an unrelated root manifest.json is present.
    assert.equal(await readBundleManifest(repoDir), null);
    await writeFile(join(repoDir, 'manifest.json'), JSON.stringify({ name: 'unrelated-root-manifest' }) + '\n', 'utf8');
    assert.equal(await readBundleManifest(repoDir), null);
    const sourceCheck = spawnSync(process.execPath, [join(repoDir, BUNDLE_ENTRYPOINT_SCRIPT), '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: FULL_DEPLOYMENT },
    });
    assert.equal(sourceCheck.status, 0, `source run.mjs --validate failed with unrelated root manifest.json: ${sourceCheck.stderr}`);
    const sourceEvent = JSON.parse(sourceCheck.stdout.trim());
    assert.equal(sourceEvent.event, 'deployment_inputs_validated');
    assert.equal(sourceEvent.build, SOURCE_BUILD);

    // Exercise the real entrypoints without Wrangler. A split introduced after
    // preflight must also stop the apply process before any build or upload.
    const splitTraffic = join(workDir, 'split-traffic.mjs');
    await writeFile(splitTraffic, `
      globalThis.fetch = async (url, { method }) => {
        if (method !== 'GET') throw new Error('unexpected mutation');
        const versions = [{ version_id: 'stable', percentage: 90 }, { version_id: 'preview', percentage: 10 }];
        if (url.endsWith('/settings')) return Response.json({ success: true, result: { bindings: [] } });
        if (url.endsWith('/deployments')) return Response.json({ success: true, result: { deployments: [{ versions }] } });
        throw new Error('unexpected request');
      };
    `);
    for (const [script, mode, flags] of [
      [bundleRunScript, FULL_DEPLOYMENT, ['--validate']],
      [bundleRunScript, RELAY_ONLY_DEPLOYMENT, ['--api-only']],
      [bundleRunScript, FRONTEND_DEPLOYMENT, []],
      [join(repoDir, BUNDLE_ENTRYPOINT_SCRIPT), RELAY_ONLY_DEPLOYMENT, []],
    ]) {
      const invocation = mode + (flags[0] ?? '');
      const summary = join(workDir, invocation + '-summary');
      const output = join(workDir, invocation + '-output');
      const run = spawnSync(process.execPath, ['--import', pathToFileURL(splitTraffic).href, script, ...flags], {
        encoding: 'utf8', windowsHide: true,
        env: { ...validateBaseEnv, GITHUB_EVENT_NAME: 'push', CLOUDFLARE_DEPLOYMENT_MODE: mode,
          GITHUB_STEP_SUMMARY: summary, GITHUB_OUTPUT: output, WINDSHARE_BUNDLE_SHA256: packaged.sha256 },
      });
      assert.equal(run.status, 0, run.stderr);
      assert.equal(JSON.parse(run.stdout.trim()).kind, 'deferred');
      assert.match(await readFile(summary, 'utf8'), /splitting traffic/);
      if (flags.length) {
        const outputs = await readFile(output, 'utf8');
        assert.match(outputs, /^operation=deferred$/m);
        assert.match(outputs, /^execution=none$/m);
      }
    }

    // Manual redeploys and rollbacks must validate offline even with a verified bundle digest.
    for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT]) {
      const check = spawnSync(process.execPath, [bundleRunScript, '--validate'], {
        encoding: 'utf8',
        windowsHide: true,
        env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: mode, INPUT_VERSION: 'v01.0.0',
          GITHUB_EVENT_NAME: 'workflow_dispatch', WINDSHARE_BUNDLE_SHA256: packaged.sha256 },
      });
      assert.equal(check.status, 0, `bundle run.mjs --validate failed for ${mode}: ${check.stderr}`);
      const event = JSON.parse(check.stdout.trim());
      assert.equal(event.event, 'deployment_inputs_validated');
      assert.equal(event.build, PREBUILT_BUILD);
      assert.equal(event.version, 'v0.1.10');
      assert.equal(event.mode, mode);
    }

    const missingToken = spawnSync(process.execPath, [bundleRunScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, CLOUDFLARE_API_TOKEN: '' },
    });
    assert.equal(missingToken.status, 1);
    assert.equal(JSON.parse(missingToken.stderr).event, 'deployment_inputs_invalid');
    assert.match(missingToken.stderr, /CLOUDFLARE_API_TOKEN/);

    // External frontend artifact accepts explicit canonical release metadata and rejects invalid versions.
    const officialFrontendEnv = {
      ...validateBaseEnv,
      CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT,
      WINDSHARE_WEB_ARTIFACT: bundleWebDistDir,
      WINDSHARE_RELEASE_VERSION: 'v0.1.10',
      WIND_BUILD_REVISION: validCommit,
    };
    const validArtifact = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: officialFrontendEnv,
    });
    assert.equal(validArtifact.status, 0, `run.mjs --validate failed for official frontend artifact: ${validArtifact.stderr}`);
    const artifactEvent = JSON.parse(validArtifact.stdout.trim());
    assert.equal(artifactEvent.event, 'deployment_inputs_validated');
    assert.equal(artifactEvent.build, ARTIFACT_BUILD);
    assert.equal(artifactEvent.version, 'v0.1.10');

    const invalidReleaseVersion = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...officialFrontendEnv, WINDSHARE_RELEASE_VERSION: 'not-a-tag' },
    });
    assert.equal(invalidReleaseVersion.status, 1);
    assert.match(invalidReleaseVersion.stderr, /Invalid release version/);

    const mismatchedBundleVersion = spawnSync(process.execPath, [bundleRunScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, WINDSHARE_RELEASE_VERSION: 'v0.1.11' },
    });
    assert.equal(mismatchedBundleVersion.status, 1);
    assert.match(mismatchedBundleVersion.stderr, /does not match bundle version/);

    // Combining a prebuilt bundle and WINDSHARE_WEB_ARTIFACT fails loudly.
    const conflicting = spawnSync(process.execPath, [bundleRunScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT, WINDSHARE_WEB_ARTIFACT: bundleWebDistDir },
    });
    assert.equal(conflicting.status, 1);
    assert.match(conflicting.stderr, /Cannot combine/);

    // WINDSHARE_WEB_ARTIFACT outside frontend mode fails identically for source and prebuilt deploys.
    for (const [label, script] of [['source', runScript], ['bundle', bundleRunScript]]) {
      const nonFrontendArtifact = spawnSync(process.execPath, [script, '--validate'], {
        encoding: 'utf8',
        windowsHide: true,
        env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: FULL_DEPLOYMENT, WINDSHARE_WEB_ARTIFACT: bundleWebDistDir },
      });
      assert.equal(nonFrontendArtifact.status, 1, `${label} run.mjs --validate should reject WINDSHARE_WEB_ARTIFACT in full mode`);
      const errorEvent = JSON.parse(nonFrontendArtifact.stderr);
      assert.equal(errorEvent.event, 'deployment_inputs_invalid');
      assert.match(errorEvent.message, /WINDSHARE_WEB_ARTIFACT is only supported when CLOUDFLARE_DEPLOYMENT_MODE=frontend/);
    }

    // Missing outer entrypoint fails verifyBundleEntrypoints.
    await rm(join(bundleDir, BUNDLE_HOST_LOCKFILE));
    await assert.rejects(() => verifyBundleEntrypoints(bundleDir), /Missing required bundle file.*package-lock\.json/);

    // Tampered VERSION fails manifest verification.
    await writeFile(join(bundleDir, BUNDLE_VERSION_FILE), `v0.1.10\n${'f'.repeat(40)}\n`, 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /does not match/);

    // Invalid bundle manifest format fails loudly with a fork-sync hint.
    await writeFile(join(bundleDir, BUNDLE_MANIFEST_FILE), JSON.stringify({ format: 'windshare-cloudflare-bundle-v99' }), 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /Unsupported cloudflare-bundle-manifest\.json format.*sync your fork/);
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});

const QUOTED_SPECIFIER = String.raw`(?:'([^'\\]+)'|"([^"\\]+)")`;
const MODULE_SPECIFIER_PATTERN = new RegExp(
  [
    String.raw`\/\*[\s\S]*?\*\/`,
    String.raw`\/\/[^\n]*`,
    String.raw`'(?:\\.|[^'\\])*'`,
    String.raw`"(?:\\.|[^"\\])*"`,
    String.raw`\`(?:\\.|[^\`\\])*\``,
    String.raw`\bimport\s+(?:type\s+)?[\w$*,\s{}]+\s+from\s*${QUOTED_SPECIFIER}`,
    String.raw`\bimport\s*${QUOTED_SPECIFIER}`,
    String.raw`\bexport\s+(?:type\s+)?(?:\*(?:\s+as\s+[\w$]+)?|\{[\w$,\s]*\})\s+from\s*${QUOTED_SPECIFIER}`,
    String.raw`\bimport\s*\(\s*${QUOTED_SPECIFIER}\s*\)`,
  ].join('|'),
  'g',
);

function extractModuleSpecifiers(source) {
  const specifiers = [];
  for (const match of source.matchAll(MODULE_SPECIFIER_PATTERN)) {
    const specifier = match.slice(1).find(Boolean);
    if (specifier) specifiers.push(specifier);
  }
  return specifiers;
}

async function verifyBundleImportClosure({
  baseDir,
  entrypoints,
  allowlist,
  allowBuildImports = false,
  allowNodeBuiltins = true,
}) {
  const allowed = new Set(allowlist);
  const wasmRequired = new Set(BUNDLE_WASM_REQUIRED_FILES);
  const visited = new Set();
  const queue = [...entrypoints];

  while (queue.length > 0) {
    const current = queue.shift();
    if (visited.has(current)) continue;
    assert(allowed.has(current), `Entrypoint ${current} is missing from bundle allowlist.`);
    visited.add(current);
    const source = await readFile(join(baseDir, current), 'utf8');
    for (const specifier of extractModuleSpecifiers(source)) {
      if (!specifier.startsWith('./') && !specifier.startsWith('../')) {
        assert(
          (allowNodeBuiltins && specifier.startsWith('node:')) || specifier.startsWith('cloudflare:'),
          `Bundle module ${current} imports disallowed bare specifier ${specifier}.`,
        );
        continue;
      }
      const resolved = posix.normalize(posix.join(posix.dirname(current), specifier));
      assert(
        resolved !== '..' && !resolved.startsWith('../') && !posix.isAbsolute(resolved),
        `Bundle module ${current} escapes bundle root via ${specifier}.`,
      );
      const buildPrefix = `${HOST_DIR_RELATIVE}/build/`;
      if (allowBuildImports && resolved.startsWith(buildPrefix)) {
        const buildEntry = resolved.slice(buildPrefix.length);
        assert(
          wasmRequired.has(buildEntry),
          `Relay module ${current} imports unverified Wasm build artifact ${resolved}.`,
        );
        continue;
      }
      assert(
        allowed.has(resolved),
        `Bundle module ${current} imports ${specifier} (${resolved}), which is missing from the bundle allowlist.`,
      );
      queue.push(resolved);
    }
  }
  return visited;
}

test('Self-contained bundle file lists cover the full local import closure of deployer and Worker entrypoints', async () => {
  const deployDir = join(repositoryRoot, SCRIPT_DIR_RELATIVE);
  const workerDir = join(deployDir, 'worker');
  const workerProductionFiles = (await readdir(workerDir))
    .filter(name => name.endsWith('.mjs') && !name.endsWith('.test.mjs'))
    .map(name => `worker/${name}`)
    .sort();
  const bundledWorkerFiles = BUNDLE_RUNTIME_SCRIPTS.filter(file => file.startsWith('worker/')).sort();
  assert.deepEqual(workerProductionFiles, bundledWorkerFiles);

  const runtimeVisited = await verifyBundleImportClosure({
    baseDir: deployDir,
    entrypoints: ['run.mjs', 'worker/frontend-entry.mjs'],
    allowlist: BUNDLE_RUNTIME_SCRIPTS,
    allowNodeBuiltins: true,
  });
  assert.deepEqual([...runtimeVisited].sort(), [...BUNDLE_RUNTIME_SCRIPTS].sort());

  const frontendVisited = await verifyBundleImportClosure({
    baseDir: deployDir,
    entrypoints: ['worker/frontend-entry.mjs'],
    allowlist: bundledWorkerFiles,
    allowNodeBuiltins: false,
  });
  assert.deepEqual([...frontendVisited].sort(), bundledWorkerFiles);

  const relayVisited = await verifyBundleImportClosure({
    baseDir: repositoryRoot,
    entrypoints: ['entry.mjs', 'console-entry.mjs'].map(file => `${HOST_DIR_RELATIVE}/${file}`),
    allowlist: BUNDLE_HOST_FILES,
    allowBuildImports: true,
  });
  const relayScripts = BUNDLE_HOST_FILES.filter(file => file.endsWith('.mjs'));
  assert.deepEqual([...relayVisited].sort(), [...relayScripts].sort());

  // Control-plane modules executed by main-source deploys must not statically
  // import release/ modules, keeping push.paths exclusions truthful.
  const controlPlaneFiles = (await readdir(deployDir))
    .filter(name => name.endsWith('.mjs') && !name.endsWith('.test.mjs'));
  for (const file of controlPlaneFiles) {
    const code = (await readFile(join(deployDir, file), 'utf8')).replace(/\/\*[\s\S]*?\*\/|\/\/[^\n]*/g, '');
    assert.doesNotMatch(
      code,
      /^\s*(?:import\s+(?:[\w$*,\s{}]+\s+from\s*)?|export\s+(?:\*(?:\s+as\s+[\w$]+)?|\{[^}]*\})\s+from\s*)['"]\.\/release\//m,
      `${file} must not statically import release/ modules`,
    );
  }
});

test('bundle import closure check rejects unlisted local modules, escapes, and bare npm imports while ignoring comments', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-closure-test-'));
  try {
    await writeFile(
      join(workDir, 'entry.mjs'),
      [
        "// import ignored from './commented.mjs';",
        "/* export * from './block-commented.mjs'; */",
        "const text = \"import fake from './string.mjs'\";",
        "import { ok } from './ok.mjs';",
        'export default ok;',
      ].join('\n'),
      'utf8',
    );
    await writeFile(join(workDir, 'ok.mjs'), 'export const ok = 1;\n', 'utf8');
    const clean = await verifyBundleImportClosure({
      baseDir: workDir,
      entrypoints: ['entry.mjs'],
      allowlist: ['entry.mjs', 'ok.mjs'],
    });
    assert.deepEqual([...clean].sort(), ['entry.mjs', 'ok.mjs']);

    await writeFile(join(workDir, 'ok.mjs'), "export { extra } from './missing.mjs';\n", 'utf8');
    await assert.rejects(
      () => verifyBundleImportClosure({ baseDir: workDir, entrypoints: ['entry.mjs'], allowlist: ['entry.mjs', 'ok.mjs'] }),
      /missing from the bundle allowlist/,
    );

    await writeFile(join(workDir, 'ok.mjs'), "export const load = () => import('./lazy-missing.mjs');\n", 'utf8');
    await assert.rejects(
      () => verifyBundleImportClosure({ baseDir: workDir, entrypoints: ['entry.mjs'], allowlist: ['entry.mjs', 'ok.mjs'] }),
      /missing from the bundle allowlist/,
    );

    await writeFile(join(workDir, 'ok.mjs'), "import '../outside.mjs';\n", 'utf8');
    await assert.rejects(
      () => verifyBundleImportClosure({ baseDir: workDir, entrypoints: ['entry.mjs'], allowlist: ['entry.mjs', 'ok.mjs'] }),
      /escapes bundle root/,
    );

    await writeFile(join(workDir, 'ok.mjs'), "import pkg from 'left-pad';\n", 'utf8');
    await assert.rejects(
      () => verifyBundleImportClosure({ baseDir: workDir, entrypoints: ['entry.mjs'], allowlist: ['entry.mjs', 'ok.mjs'] }),
      /disallowed bare specifier/,
    );
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
