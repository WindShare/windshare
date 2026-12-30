import { realpathSync } from 'node:fs';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import { RELEASE_VERSION_PATTERN } from '../configuration.mjs';

const SAFE_ASSET_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/;
const CHECKSUM_LINE_PATTERN = /^([0-9a-fA-F]{64})\s+\*?(.+)$/;
const LEGACY_CLI_TARGET = /^(?:darwin|linux|windows)-(?:amd64|arm64)\.(?:tar\.gz|zip)$/;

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
  if (filename.startsWith(`windshare-cli-${version}-`) || filename.startsWith(`windshare-desktop-${version}-`)) return true;
  // The old CLI prefix also names source bundles. Only mirror actual platform archives.
  const legacyPrefix = `windshare-${version}-`;
  return filename.startsWith(legacyPrefix) && LEGACY_CLI_TARGET.test(filename.slice(legacyPrefix.length));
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

export function parseCliArgs(argv) {
  const { values } = parseArgs({
    args: argv,
    options: {
      version: { type: 'string' },
      checksums: { type: 'string' },
      out: { type: 'string' },
    },
    strict: true,
    allowPositionals: false,
  });
  const version = values.version?.trim() ?? '';
  const checksums = values.checksums ?? '';
  const out = values.out ?? '';
  if (!version || !checksums.trim() || !out.trim()) {
    throw new Error('Usage: downloads.mjs --version <vX.Y.Z> --checksums <SHA256SUMS> --out <dir>');
  }
  return { version, checksums, out };
}

function isDirectEntrypoint() {
  if (!process.argv[1]) return false;
  try {
    return realpathSync(resolve(process.argv[1])) === realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return false;
  }
}

if (isDirectEntrypoint()) {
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
