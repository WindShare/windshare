import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { buildDownloadsManifest, writeCloudflareDownloadsMetadata } from './downloads.mjs';

test('release downloads metadata generator filters client packages from SHA256SUMS', async () => {
  const sha = 'a'.repeat(64);
  const checksums = [
    `${sha}  windshare-v0.1.9-source.zip`,
    `${sha}  wsrelay-v0.1.9-linux-amd64.tar.gz`,
    `${sha}  windshare-v0.1.9-windows-amd64.zip`,
    `${sha}  windshare-v0.1.9-darwin-arm64.tar.gz`,
    `${sha}  windshare-desktop-v0.1.9-darwin-arm64.dmg`,
  ].join('\n') + '\n';

  const manifest = buildDownloadsManifest('v0.1.9', checksums);
  assert.deepEqual(manifest, {
    version: 'v0.1.9',
    files: [
      'windshare-desktop-v0.1.9-darwin-arm64.dmg',
      'windshare-v0.1.9-darwin-arm64.tar.gz',
      'windshare-v0.1.9-windows-amd64.zip',
    ],
  });

  assert.throws(() => buildDownloadsManifest('v01.0.0', checksums), /Invalid release version/);
  assert.throws(() => buildDownloadsManifest('v0.1.9', `${sha}  windshare-v0.1.9-source.zip\n`), /No client download assets/);
  assert.throws(() => buildDownloadsManifest('v0.1.9', 'not-a-checksum-line\n'), /Unrecognized SHA256SUMS/);
  assert.throws(() => buildDownloadsManifest('v0.1.9', `${sha}  ../escape.zip\n`), /Unsafe filename/);

  const tmp = mkdtempSync(join(tmpdir(), 'windshare-cf-downloads-'));
  try {
    const sumsPath = join(tmp, 'SHA256SUMS');
    const outDir = join(tmp, 'out');
    writeFileSync(sumsPath, checksums, 'utf8');
    await writeCloudflareDownloadsMetadata({ version: 'v0.1.9', checksumsPath: sumsPath, outDir });
    assert.equal(readFileSync(join(outDir, 'latest'), 'utf8'), 'v0.1.9\n');
    assert.deepEqual(JSON.parse(readFileSync(join(outDir, 'manifest.json'), 'utf8')), manifest);
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});
