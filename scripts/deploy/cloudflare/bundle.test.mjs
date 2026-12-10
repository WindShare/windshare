import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  BUNDLE_FORMAT,
  BUNDLE_HOST_FILES,
  BUNDLE_MANIFEST_FILE,
  BUNDLE_RUNTIME_SCRIPTS,
  BUNDLE_VERSION_FILE,
  extractVerifiedBundle,
  packageCloudflareBundle,
  readBundleManifest,
  validateTarListing,
  verifyPrebuiltArtifacts,
} from './bundle.mjs';
import { FRONTEND_DEPLOYMENT, FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT } from './configuration.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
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

  for (const script of BUNDLE_RUNTIME_SCRIPTS) {
    await cp(join(repositoryRoot, 'scripts/deploy/cloudflare', script), join(scriptsDst, script));
  }
  for (const file of BUNDLE_HOST_FILES) {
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

test('validateTarListing rejects symlinks, hardlinks, traversal, absolute paths, and root escapes', () => {
  const root = 'windshare-cloudflare-v0.1.10';
  const validNames = [
    `${root}/`,
    `${root}/VERSION`,
    `${root}/bundle.json`,
    `${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  const validVerbose = [
    `drwxr-xr-x 0/0 0 2026-01-01 00:00 ${root}/`,
    `-rw-r--r-- 0/0 50 2026-01-01 00:00 ${root}/VERSION`,
    `-rw-r--r-- 0/0 120 2026-01-01 00:00 ${root}/bundle.json`,
    `-rw-r--r-- 0/0 16 2026-01-01 00:00 ${root}/web/dist/.well-known/windshare-network`,
  ].join('\n');
  assert.equal(validateTarListing(validNames, validVerbose, root).length, 4);

  const rejected = [
    ['empty archive', '', ''],
    ['symlink entry', `${root}/link`, `lrwxrwxrwx 0/0 0 2026-01-01 00:00 ${root}/link -> /etc/passwd`],
    ['hardlink entry', `${root}/hard`, `hrw-r--r-- 0/0 0 2026-01-01 00:00 ${root}/hard link to ${root}/VERSION`],
    ['absolute path', `/etc/passwd`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 /etc/passwd`],
    ['parent traversal', `${root}/../escape`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/../escape`],
    ['backslash path', `${root}\\evil`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}\\evil`],
    ['wrong top-level root', `other-v0.1.10/VERSION`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 other-v0.1.10/VERSION`],
    ['line count mismatch', `${root}/a\n${root}/b`, `-rw-r--r-- 0/0 10 2026-01-01 00:00 ${root}/a`],
  ];
  for (const [label, names, verbose] of rejected) {
    assert.throws(() => validateTarListing(names, verbose, root), label);
  }
});

test('packageCloudflareBundle and extractVerifiedBundle round-trip curated artifacts and verify manifests', async () => {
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
      prebuilt: true,
    });
    // .gitignore inside build/ is excluded while dotfiles inside web/dist/ (.well-known) are preserved.
    await assert.rejects(readFile(join(bundleDir, 'relay-rust/crates/relay-cloudflare/build/.gitignore')));
    assert.equal(await readFile(join(bundleDir, 'web/dist/.well-known/windshare-network'), 'utf8'), '{"payload":"x"}\n');

    await verifyPrebuiltArtifacts(bundleDir, FULL_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, RELAY_ONLY_DEPLOYMENT);
    await verifyPrebuiltArtifacts(bundleDir, FRONTEND_DEPLOYMENT);

    // Source checkout without bundle.json returns null.
    assert.equal(await readBundleManifest(repoDir), null);

    // Extracted bundle passes run.mjs --validate-only for full, relay-only, and frontend modes.
    const validateBaseEnv = {
      ...process.env,
      CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
      CLOUDFLARE_WORKER_NAME: 'bundle-validate',
      WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
    };
    for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT]) {
      const check = spawnSync(process.execPath, [join(bundleDir, 'scripts/deploy/cloudflare/run.mjs'), '--validate-only'], {
        encoding: 'utf8',
        windowsHide: true,
        env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: mode },
      });
      assert.equal(check.status, 0, `run.mjs --validate-only failed for ${mode}: ${check.stderr}`);
    }

    // Tampered VERSION fails manifest verification.
    await writeFile(join(bundleDir, BUNDLE_VERSION_FILE), `v0.1.10\n${'f'.repeat(40)}\n`, 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /does not match/);

    // Invalid bundle.json format fails loudly.
    await writeFile(join(bundleDir, BUNDLE_MANIFEST_FILE), JSON.stringify({ format: 'wrong', prebuilt: true }), 'utf8');
    await assert.rejects(() => readBundleManifest(bundleDir), /Unsupported/);
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
