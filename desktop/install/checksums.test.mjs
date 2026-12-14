import assert from 'node:assert/strict';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { resolveDesktopPackagingPlan } from '../package.mjs';
import { resolveMacosDiskImagePlan } from './macos/plan.mjs';
import { sha256File, verifyArtifactChecksum, writeChecksumManifest } from './checksums.mjs';

test('both macOS stages agree on the checksum source even with stale outputs', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-checksums-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const env = { WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: ' SHA256SUMS ' };
  const archive = resolveDesktopPackagingPlan({ platform: 'darwin', arch: 'x64', argv: ['debug'], env });
  const options = { profile: 'debug', architecture: 'x64', env };
  const image = resolveMacosDiskImagePlan(options, 'unnotarized');
  assert.equal(image.archiveManifest, archive.checksumManifestName);
  assert.equal(image.archiveName, archive.archiveName);
  const path = join(dir, archive.archiveName);
  await writeFile(path, 'payload');
  const entry = { hash: await sha256File(path), filename: archive.archiveName };
  const manifest = join(dir, archive.checksumManifestName);
  const other = { ...entry, filename: entry.filename + '.old' };
  await writeChecksumManifest(manifest, [other, entry]);
  await verifyArtifactChecksum(path, image.archiveManifest);
  await writeFile(path + '.sha256', entry.hash + '\n');
  await verifyArtifactChecksum(path, null);
  for (const entries of [[other], [entry, entry]]) {
    await writeChecksumManifest(manifest, entries);
    await assert.rejects(verifyArtifactChecksum(path, image.archiveManifest), /Expected one checksum/u);
  }
  await writeChecksumManifest(manifest, [entry]);
  await writeFile(path, 'changed');
  for (const source of [null, image.archiveManifest]) {
    await assert.rejects(verifyArtifactChecksum(path, source), /Checksum mismatch/u);
  }
});
