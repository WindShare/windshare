import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import clientReleases from '../../../../testdata/release/client-downloads.json' with { type: 'json' };
import macosRelease from '../../../../testdata/release/macos-dmg.json' with { type: 'json' };
import { buildDownloadsManifest, parseCliArgs, writeCloudflareDownloadsMetadata } from './downloads.mjs';

test('release downloads metadata generator filters client packages from SHA256SUMS', async () => {
  const sha = 'a'.repeat(64);
  const checksums = [
    `${sha}  windshare-v0.1.9-source.zip`,
    `${sha}  wsrelay-v0.1.9-linux-amd64.tar.gz`,
    `${sha}  windshare-cli-v0.1.9-windows-x64.zip`,
    `${sha}  windshare-cli-v0.1.9-darwin-arm64.tar.gz`,
    `${sha}  windshare-desktop-v0.1.9-darwin-arm64.dmg`,
    `${sha}  windshare-desktop-v0.1.9-linux-x64.deb`,
    `${sha}  windshare-desktop-v0.1.9-linux-x64.tar.gz`,
    `${sha}  windshare-desktop-v0.1.9-linux-arm64.deb`,
    `${sha}  windshare-desktop-v0.1.9-linux-arm64.tar.gz`,
  ].join('\n') + '\n';

  const manifest = buildDownloadsManifest('v0.1.9', checksums);
  assert.deepEqual(manifest, {
    version: 'v0.1.9',
    files: [
      'windshare-cli-v0.1.9-darwin-arm64.tar.gz',
      'windshare-cli-v0.1.9-windows-x64.zip',
      'windshare-desktop-v0.1.9-darwin-arm64.dmg',
      'windshare-desktop-v0.1.9-linux-arm64.deb',
      'windshare-desktop-v0.1.9-linux-arm64.tar.gz',
      'windshare-desktop-v0.1.9-linux-x64.deb',
      'windshare-desktop-v0.1.9-linux-x64.tar.gz',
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

test('mirrors all and only client assets across the CLI rename', () => {
  for (const { version, cli, desktop, excluded } of clientReleases) {
    const files = [...desktop, ...cli];
    const sums = [...files, ...excluded].map(name => `${'a'.repeat(64)}  ${name}`).join('\n');
    assert.deepEqual(buildDownloadsManifest(version, sums), { version, files: files.toSorted() });
  }
});

test('mirror metadata preserves DMG names and notarization markers from the release checksums', () => {
  const { version, images } = macosRelease;
  const files = images.map(image => image.filename);
  const sums = files.map(file => `${'a'.repeat(64)}  ${file}`).join('\n');
  assert.deepEqual(buildDownloadsManifest(version, sums), { version, files: files.toSorted() });
});

test('downloads CLI argument parsing supports standard flags and rejects missing or unknown arguments', () => {
  assert.deepEqual(
    parseCliArgs(['--version', 'v0.1.9', '--checksums=SHA256SUMS', '--out', 'cloudflare-downloads']),
    { version: 'v0.1.9', checksums: 'SHA256SUMS', out: 'cloudflare-downloads' },
  );
  assert.throws(() => parseCliArgs(['--version', 'v0.1.9']), /Usage: downloads\.mjs/);
  assert.throws(() => parseCliArgs(['--version', 'v0.1.9', '--checksums', 'SHA256SUMS', '--out', '   ']), /Usage: downloads\.mjs/);
  assert.throws(() => parseCliArgs(['--unknown', 'value']), /Unknown option/);
  assert.throws(() => parseCliArgs(['positional']), /Unexpected argument/);
});
