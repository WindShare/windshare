import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  BUNDLE_FORMAT,
  BUNDLE_FRONTEND_FILES,
  BUNDLE_MANIFEST_FILE,
  BUNDLE_RELAY_FILES,
  BUNDLE_VERSION_FILE,
  bundlePaths,
  extractVerifiedBundle,
  packageCloudflareBundle,
  readBundleManifest,
  stripWranglerBuildSection,
  validateTarListing,
  verifyPrebuiltArtifacts,
} from './bundle.mjs';
import { FRONTEND_DEPLOYMENT, FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT } from './configuration.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
const runScript = join(repositoryRoot, 'scripts/deploy/cloudflare/run.mjs');
const validCommit = '0123456789abcdef0123456789abcdef01234567';

async function createSyntheticRepo(baseDir) {
  const scriptsDst = join(baseDir, 'scripts/deploy/cloudflare');
  const hostDst = join(baseDir, 'relay-rust/crates/relay-cloudflare');
  const buildDst = join(hostDst, 'build');
  const webDst = join(baseDir, 'web/dist');
  await mkdir(scriptsDst, { recursive: true });
  await mkdir(join(buildDst, 'worker'), { recursive: true });
  await mkdir(join(webDst, 'assets'), { recursive: true });
  await mkdir(join(webDst, '.well-known'), { recursive: true });

  for (const file of BUNDLE_FRONTEND_FILES) {
    await cp(join(repositoryRoot, 'scripts/deploy/cloudflare', file), join(scriptsDst, file));
  }
  for (const file of BUNDLE_RELAY_FILES) {
    await cp(join(repositoryRoot, 'relay-rust/crates/relay-cloudflare', file), join(hostDst, file));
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

test('stripWranglerBuildSection removes [build] tables while retaining migrations and bindings', () => {
  const source = [
    'name = "windshare-relay-cloudflare"',
    'main = "entry.mjs"',
    '',
    '[build]',
    'command = "worker-build --release --locked"',
    '',
    '[build.upload]',
    'format = "modules"',
    '',
    '[[migrations]]',
    'tag = "v1"',
    'new_sqlite_classes = ["ShareRelayObject"]',
    '',
  ].join('\n');
  const stripped = stripWranglerBuildSection(source);
  assert.doesNotMatch(stripped, /\[build/);
  assert.doesNotMatch(stripped, /worker-build/);
  assert.match(stripped, /\[\[migrations\]\]/);
  assert.match(stripped, /ShareRelayObject/);
  assert.throws(() => stripWranglerBuildSection('build = { command = "echo bad" }\n'), /inline build/);
});

test('validateTarListing enforces passive bundle allowlist and rejects links, traversal, and deployer files', () => {
  const root = 'windshare-cloudflare-v0.1.10';
  const validNames = [
    `${root}/`,
    `${root}/VERSION`,
    `${root}/manifest.json`,
    `${root}/relay/`,
    `${root}/relay/wrangler.toml`,
    `${root}/relay/entry.mjs`,
    `${root}/relay/build/`,
    `${root}/relay/build/index.js`,
    `${root}/frontend/`,
    `${root}/frontend/frontend-entry.mjs`,
    `${root}/web/`,
    `${root}/web/dist/`,
    `${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  const validVerbose = [
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/VERSION`,
    `-rw-r--r-- 0/0 120 2026-01-01 00:00 ${root}/manifest.json`,
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/relay/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay/wrangler.toml`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay/entry.mjs`,
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/relay/build/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/relay/build/index.js`,
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/frontend/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/frontend/frontend-entry.mjs`,
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/web/`,
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/web/dist/`,
    `-rw-r--r-- 0/0 16 2026-01-01 00:00 ${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  assert.equal(validateTarListing(validNames, validVerbose, root).length, 13);

  const rejected = [
    ['empty archive', '', ''],
    ['symlink entry', `${root}/relay/link`, `lrwxrwxrwx 0/0 0 2026-01-01 00:00 ${root}/relay/link -> /etc/passwd`],
    ['hardlink entry', `${root}/relay/hard`, `hrw-r--r-- 0/0 0 2026-01-01 00:00 ${root}/relay/hard link to ${root}/VERSION`],
    ['absolute path', '/etc/passwd', '-rw-r--r-- 0/0 10 2026-01-01 00:00 /etc/passwd'],
    ['parent traversal', `${root}/../escape`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/../escape`],
    ['backslash path', `${root}\\evil`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}\\evil`],
    ['wrong top-level root', 'other-v0.1.10/VERSION', '-rw-r--r-- 0/0 10 2026-01-01 00:00 other-v0.1.10/VERSION'],
    ['line count mismatch', `${root}/VERSION\n${root}/manifest.json`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/VERSION`],
    ['deployer scripts smuggled', `${root}/scripts/deploy/cloudflare/run.mjs`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/scripts/deploy/cloudflare/run.mjs`],
    ['host package.json smuggled', `${root}/relay/package.json`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/relay/package.json`],
    ['lockfile smuggled', `${root}/relay/package-lock.json`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/relay/package-lock.json`],
    ['node_modules smuggled', `${root}/relay/build/node_modules/evil/index.js`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/relay/build/node_modules/evil/index.js`],
    ['unexpected frontend script', `${root}/frontend/run.mjs`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/frontend/run.mjs`],
  ];
  for (const [label, names, verbose] of rejected) {
    assert.throws(() => validateTarListing(names, verbose, root), label);
  }
});

test('packageCloudflareBundle and extractVerifiedBundle round-trip passive artifacts and validate via repo run.mjs', async () => {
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

    const { bundleDir, manifest } = await extractVerifiedBundle({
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

    const paths = bundlePaths(bundleDir);
    // Deployer scripts and host npm manifests must never be packaged.
    await assert.rejects(readFile(join(bundleDir, 'scripts/deploy/cloudflare/run.mjs')));
    await assert.rejects(readFile(join(paths.relayDir, 'package.json')));
    await assert.rejects(readFile(join(paths.relayDir, 'package-lock.json')));
    // Packaged wrangler.toml must have [build] stripped.
    const packagedWrangler = await readFile(paths.wranglerConfig, 'utf8');
    assert.doesNotMatch(packagedWrangler, /\[build\]/);
    assert.doesNotMatch(packagedWrangler, /worker-build/);
    // .gitignore inside build/ is excluded while dotfiles inside web/dist/ (.well-known) are preserved.
    await assert.rejects(readFile(join(paths.wasmBuildDir, '.gitignore')));
    assert.equal(await readFile(join(paths.webDistDir, '.well-known/windshare-network'), 'utf8'), '{"payload":"x"}\n');

    await verifyPrebuiltArtifacts(bundleDir);
    await verifyPrebuiltArtifacts(bundleDir, FULL_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, RELAY_ONLY_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, FRONTEND_DEPLOYMENT);

    // Source checkout without manifest.json returns null.
    assert.equal(await readBundleManifest(repoDir), null);

    // Repository run.mjs consumes the passive bundle via WINDSHARE_CLOUDFLARE_BUNDLE in all modes.
    const validateBaseEnv = {
      ...process.env,
      WINDSHARE_CLOUDFLARE_BUNDLE: bundleDir,
      CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
      CLOUDFLARE_WORKER_NAME: 'bundle-validate',
      WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
    };
    delete validateBaseEnv.WINDSHARE_WEB_ARTIFACT;
    for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT]) {
      const check = spawnSync(process.execPath, [runScript, '--validate-only'], {
        encoding: 'utf8',
        windowsHide: true,
        env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: mode },
      });
      assert.equal(check.status, 0, `run.mjs --validate-only failed for ${mode}: ${check.stderr}`);
    }

    // External frontend artifact accepts explicit canonical release metadata and rejects invalid versions.
    const officialFrontendEnv = {
      ...validateBaseEnv,
      CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT,
      WINDSHARE_WEB_ARTIFACT: paths.webDistDir,
      WINDSHARE_RELEASE_VERSION: 'v0.1.10',
      WIND_BUILD_REVISION: validCommit,
    };
    delete officialFrontendEnv.WINDSHARE_CLOUDFLARE_BUNDLE;
    const validArtifact = spawnSync(process.execPath, [runScript, '--validate-only'], {
      encoding: 'utf8',
      windowsHide: true,
      env: officialFrontendEnv,
    });
    assert.equal(validArtifact.status, 0, `run.mjs --validate-only failed for official frontend artifact: ${validArtifact.stderr}`);

    const invalidReleaseVersion = spawnSync(process.execPath, [runScript, '--validate-only'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...officialFrontendEnv, WINDSHARE_RELEASE_VERSION: 'not-a-tag' },
    });
    assert.equal(invalidReleaseVersion.status, 1);
    assert.match(invalidReleaseVersion.stderr, /Invalid release version/);

    const mismatchedBundleVersion = spawnSync(process.execPath, [runScript, '--validate-only'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, WINDSHARE_RELEASE_VERSION: 'v0.1.11' },
    });
    assert.equal(mismatchedBundleVersion.status, 1);
    assert.match(mismatchedBundleVersion.stderr, /does not match bundle version/);

    // Combining WINDSHARE_CLOUDFLARE_BUNDLE and WINDSHARE_WEB_ARTIFACT fails loudly.
    const conflicting = spawnSync(process.execPath, [runScript, '--validate-only'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT, WINDSHARE_WEB_ARTIFACT: paths.webDistDir },
    });
    assert.equal(conflicting.status, 1);
    assert.match(conflicting.stderr, /Cannot combine/);

    // Missing manifest.json under WINDSHARE_CLOUDFLARE_BUNDLE fails loudly.
    const missingManifest = spawnSync(process.execPath, [runScript, '--validate-only'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...validateBaseEnv, WINDSHARE_CLOUDFLARE_BUNDLE: repoDir },
    });
    assert.equal(missingManifest.status, 1);
    assert.match(missingManifest.stderr, /missing manifest\.json/);

    // Tampered VERSION fails manifest verification.
    await writeFile(join(bundleDir, BUNDLE_VERSION_FILE), `v0.1.10\n${'f'.repeat(40)}\n`, 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /does not match/);

    // Invalid manifest.json format fails loudly with a fork-sync hint.
    await writeFile(join(bundleDir, BUNDLE_MANIFEST_FILE), JSON.stringify({ format: 'windshare-cloudflare-bundle-v99' }), 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /Unsupported.*sync your fork/);
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
