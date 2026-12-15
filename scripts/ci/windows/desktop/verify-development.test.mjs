import assert from 'node:assert/strict';
import { appendFile, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { createArtifactRecorder, verifyArtifactChecksum } from '../../../../desktop/install/checksums.mjs';
import { verifyDevelopmentInstallers } from './verify-development.mjs';

const manifest = 'SHA256SUMS-desktop-windows-amd64';
const classic = 'windshare-desktop-windows-amd64-debug.exe';
const sparse = 'windshare-desktop-windows-amd64-debug-sparse-msix.exe';

async function fixture(t) {
  const directory = await mkdtemp(join(tmpdir(), 'windshare-ci-artifacts-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  async function build(filename, checksum) {
    const path = join(directory, filename);
    await writeFile(path, filename);
    const recorder = createArtifactRecorder(directory, checksum);
    await recorder.record(path);
    await recorder.finish();
  }
  await build(classic, manifest);
  return { directory, build };
}

test('Classic keeps its manifest until uninstall even when signing finishes first', async t => {
  const { directory, build } = await fixture(t);
  const signed = Promise.withResolvers();
  const original = await readFile(join(directory, manifest), 'utf8');
  await verifyDevelopmentInstallers(directory, async (operation, args, env) => {
    switch (operation) {
      case 'smoke_classic':
        await signed.promise;
        assert.equal(await readFile(join(directory, manifest), 'utf8'), original);
        break;
      case 'package_sparse':
        assert.equal(env.WINDSHARE_DESKTOP_OUT, directory);
        assert.equal(env.WINDSHARE_WINDOWS_REGISTRATION_MODE, 'sparse-msix');
        await build(sparse, env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST);
        break;
      case 'verify_signing':
        signed.resolve();
        break;
      default:
        assert.fail(operation);
    }
  });
  for (const file of [classic, sparse]) await verifyArtifactChecksum(join(directory, file), manifest);
});

for (const failure of ['package_sparse', 'verify_signing']) {
  test(`${failure} failure still lets Classic finish and reports both failures`, async () => {
    const failed = Promise.withResolvers();
    const checks = verifyDevelopmentInstallers('unused', async operation => {
      if (operation === failure) {
        failed.resolve();
        throw new Error(operation);
      }
      if (operation === 'smoke_classic') {
        await failed.promise;
        throw new Error(operation);
      }
    });
    await assert.rejects(checks, error => {
      assert.ok(error instanceof AggregateError);
      assert.deepEqual(error.errors.map(cause => cause.message), ['smoke_classic', failure]);
      return true;
    });
  });
}

for (const [unexpected, pattern] of [
  ['extra.EXE', /Unexpected Windows installers/u],
  [manifest, /Expected only .*debug\.exe in/u],
  [manifest + '-sparse-msix', /Expected only .*debug-sparse-msix\.exe in/u],
]) {
  test(`unexpected output in ${unexpected} keeps both original manifests`, async t => {
    const { directory, build } = await fixture(t);
    const sparseManifest = manifest + '-sparse-msix';
    await build(sparse, sparseManifest);
    if (unexpected.endsWith('.EXE')) {
      await writeFile(join(directory, unexpected), 'unrecorded');
    } else {
      await appendFile(join(directory, unexpected), '0'.repeat(64) + '  extra.exe\n');
    }
    const snapshots = () => Promise.all([manifest, sparseManifest].map(name => readFile(join(directory, name), 'utf8')));
    const original = await snapshots();
    await assert.rejects(verifyDevelopmentInstallers(directory, async () => {}), pattern);
    assert.deepEqual(await snapshots(), original);
  });
}

test('a replaced Classic installer prevents publication of the combined manifest', async t => {
  const { directory, build } = await fixture(t);
  const original = await readFile(join(directory, manifest), 'utf8');
  await assert.rejects(verifyDevelopmentInstallers(directory, async (operation, args, env) => {
    if (operation === 'package_sparse') await build(sparse, env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST);
    if (operation === 'verify_signing') await writeFile(join(directory, classic), 'replaced');
  }), /Checksum mismatch/u);
  assert.equal(await readFile(join(directory, manifest), 'utf8'), original);
});
