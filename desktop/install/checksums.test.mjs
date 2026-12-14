import assert from 'node:assert/strict';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { resolveDesktopPackagingPlan } from '../package.mjs';
import { resolveMacosDiskImagePlan } from './macos/plan.mjs';
import { sha256File, verifyArtifactChecksum, writeArtifactChecksums } from './checksums.mjs';

test('both macOS stages agree on the checksum source even with stale outputs', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-checksums-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const env = { WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: ' SHA256SUMS ' };
  const archive = resolveDesktopPackagingPlan({ platform: 'darwin', arch: 'x64', argv: ['debug'], env });
  const { archiveName } = archive.macosConfig.forPayload({}, () => 'x86_64');
  const image = resolveMacosDiskImagePlan({ profile: 'debug', env }, 'unnotarized', [archiveName]);
  assert.equal(image.checksumManifestName, archive.checksumManifestName);
  assert.equal(image.archiveName, archiveName);
  const path = join(dir, archiveName);
  await writeFile(path, 'payload');
  const entry = { hash: await sha256File(path), filename: archiveName };
  const manifest = archive.checksumManifestName;
  const other = { ...entry, filename: entry.filename + '.old' };
  await writeArtifactChecksums(dir, manifest, [other, entry]);
  await verifyArtifactChecksum(path, image.checksumManifestName);
  await writeFile(path + '.sha256', entry.hash + '\n');
  await verifyArtifactChecksum(path, null);
  for (const entries of [[other], [entry, entry]]) {
    await writeArtifactChecksums(dir, manifest, entries);
    await assert.rejects(verifyArtifactChecksum(path, image.checksumManifestName), /Expected one checksum/u);
  }
  await writeArtifactChecksums(dir, manifest, [entry]);
  await writeFile(path, 'changed');
  for (const source of [null, image.checksumManifestName]) {
    await assert.rejects(verifyArtifactChecksum(path, source), /Checksum mismatch/u);
  }
});

test('local DMGs retain independent checksums across versions and distribution modes', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-sidecars-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const files = ['v1-arm64.dmg', 'v1-arm64-unnotarized.dmg', 'v2-arm64.dmg'];
  for (const filename of files) {
    const path = join(dir, filename);
    await writeFile(path, filename);
    await writeArtifactChecksums(dir, null, [{ hash: await sha256File(path), filename }]);
  }
  const entries = [];
  for (const file of files) entries.push(await verifyArtifactChecksum(join(dir, file), null));
  await writeArtifactChecksums(dir, 'SHA256SUMS', entries);
  for (const file of files) await verifyArtifactChecksum(join(dir, file), 'SHA256SUMS');
  await assert.rejects(writeArtifactChecksums(dir, files[0], entries), /overwrite/u);
  assert.equal(await readFile(join(dir, files[0]), 'utf8'), files[0]);
});
