import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const RELEASE_VERSION_PATTERN = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;
const SAFE_ASSET_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/;
const CHECKSUM_LINE_PATTERN = /^([0-9a-fA-F]{64})\s+\*?(.+)$/;

export function parseChecksumsFile(text) {
  const entries = [];
  const seen = new Set();
  for (const rawLine of text.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    const match = CHECKSUM_LINE_PATTERN.exec(line);
    if (!match) {
      throw new Error(`Unrecognized SHA256SUMS line: ${line}`);
    }
    const sha256 = match[1].toLowerCase();
    const filename = match[2].trim();
    if (!SAFE_ASSET_NAME_PATTERN.test(filename) || filename === '.' || filename === '..') {
      throw new Error(`Unsafe filename in SHA256SUMS: ${filename}`);
    }
    if (seen.has(filename)) {
      throw new Error(`Duplicate entry in SHA256SUMS: ${filename}`);
    }
    seen.add(filename);
    entries.push({ sha256, filename });
  }
  return entries;
}

export function isClientDownloadAsset(version, filename) {
  if (!RELEASE_VERSION_PATTERN.test(version)) return false;
  if (!SAFE_ASSET_NAME_PATTERN.test(filename) || filename === '.' || filename === '..') return false;
  if (filename === `windshare-${version}-source.zip`) return false;
  return filename.startsWith(`windshare-${version}-`) || filename.startsWith(`windshare-desktop-${version}-`);
}

export function buildDownloadsManifest(version, checksumsText) {
  if (!RELEASE_VERSION_PATTERN.test(version)) {
    throw new Error(`Invalid release version: ${version}`);
  }
  const entries = parseChecksumsFile(checksumsText);
  const files = entries
    .map(entry => entry.filename)
    .filter(filename => isClientDownloadAsset(version, filename))
    .sort((left, right) => (left < right ? -1 : left > right ? 1 : 0));
  if (files.length === 0) {
    throw new Error(`No client download assets found in SHA256SUMS for ${version}.`);
  }
  return { version, files };
}

export async function writeCloudflareDownloadsMetadata({ version, checksumsPath, outDir }) {
  const checksumsText = await readFile(checksumsPath, 'utf8');
  const manifest = buildDownloadsManifest(version, checksumsText);
  await mkdir(outDir, { recursive: true });
  await writeFile(join(outDir, 'latest'), `${manifest.version}\n`, 'utf8');
  await writeFile(join(outDir, 'manifest.json'), `${JSON.stringify(manifest, null, 2)}\n`, 'utf8');
  return manifest;
}

function parseCliArgs(argv) {
  const args = { version: '', checksums: '', out: '' };
  for (let index = 0; index < argv.length; index += 1) {
    const flag = argv[index];
    const value = argv[index + 1];
    if (flag === '--version' && value) {
      args.version = value;
      index += 1;
    } else if (flag === '--checksums' && value) {
      args.checksums = value;
      index += 1;
    } else if (flag === '--out' && value) {
      args.out = value;
      index += 1;
    } else {
      throw new Error(`Unexpected argument: ${flag}`);
    }
  }
  if (!args.version || !args.checksums || !args.out) {
    throw new Error('Usage: release-downloads.mjs --version <vX.Y.Z> --checksums <SHA256SUMS> --out <dir>');
  }
  return args;
}

const isEntrypoint = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isEntrypoint) {
  const parsed = parseCliArgs(process.argv.slice(2));
  const manifest = await writeCloudflareDownloadsMetadata({
    version: parsed.version,
    checksumsPath: resolve(parsed.checksums),
    outDir: resolve(parsed.out),
  });
  console.log(JSON.stringify({
    event: 'cloudflare_downloads_metadata_generated',
    version: manifest.version,
    assets: manifest.files.length,
  }));
}
