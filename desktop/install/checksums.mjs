import { createHash } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { readFile, writeFile } from 'node:fs/promises';
import { basename, dirname, join } from 'node:path';

const SAFE_MANIFEST_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/u;

export function parseChecksumManifestName(raw) {
  const trimmed = raw?.trim() || null;
  if (!trimmed) return null;
  if (!SAFE_MANIFEST_NAME_PATTERN.test(trimmed)) {
    throw new Error(`Invalid WINDSHARE_DESKTOP_CHECKSUM_MANIFEST filename: "${trimmed}"`);
  }
  return trimmed;
}

// A debug archive can be several hundred MB. Keep the peak memory cost independent of image size.
export async function sha256File(path) {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  return hash.digest('hex');
}

export async function writeArtifactChecksums(directory, manifestName, entries) {
  if (!manifestName) {
    for (const { hash, filename } of entries) {
      await writeFile(join(directory, filename + '.sha256'), hash + '\n');
    }
    return;
  }
  if (entries.some(({ filename }) => filename.toLowerCase() === manifestName.toLowerCase())) {
    throw new Error(`Checksum manifest would overwrite an artifact: ${manifestName}`);
  }
  const path = join(directory, manifestName);
  const sorted = entries.toSorted((left, right) => left.filename.localeCompare(right.filename, 'en'));
  await writeFile(path, sorted.map(({ hash, filename }) => `${hash}  ${filename}\n`).join(''));
}

async function readManifest(directory, manifestName) {
  const content = await readFile(join(directory, manifestName), 'utf8');
  return content.split(/\r?\n/u).filter(line => line.length > 0).map(line => {
    const match = /^([a-f0-9]{64})  (.+)$/u.exec(line);
    if (!match) throw new Error(`Malformed checksum entry in ${manifestName}`);
    return { hash: match[1], filename: match[2] };
  });
}

async function verifyHash(path, expected) {
  const filename = basename(path);
  if (expected !== await sha256File(path)) throw new Error(`Checksum mismatch: ${filename}`);
  return { hash: expected, filename };
}

export async function verifyArtifactChecksum(path, manifestName) {
  // A reused output directory may contain stale sidecars. Only trust the configured source.
  if (!manifestName) return verifyHash(path, (await readFile(path + '.sha256', 'utf8')).trim());
  const filename = basename(path);
  const entries = await readManifest(dirname(path), manifestName);
  const matches = entries.filter(entry => entry.filename === filename);
  if (matches.length !== 1) throw new Error(`Expected one checksum for ${filename} in ${manifestName}`);
  return verifyHash(path, matches[0].hash);
}

// Merging single-output builds must never silently drop an unexpected entry.
export async function verifySingleArtifactManifest(path, manifestName) {
  const filename = basename(path);
  const entries = await readManifest(dirname(path), manifestName);
  if (entries.length !== 1 || entries[0].filename !== filename) {
    const found = entries.map(entry => entry.filename).join(', ') || '(empty)';
    throw new Error(`Expected only ${filename} in ${manifestName}, found ${found}`);
  }
  return verifyHash(path, entries[0].hash);
}

// A sidecar describes one finished artifact even if another package fails later.
// A manifest describes the entire build and can be published only after it succeeds.
export function createArtifactRecorder(directory, manifestName) {
  const entries = [];
  return {
    async record(path) {
      const entry = { hash: await sha256File(path), filename: basename(path) };
      if (manifestName) entries.push(entry);
      else await writeArtifactChecksums(directory, null, [entry]);
      return entry.hash;
    },
    async finish() {
      if (manifestName) await writeArtifactChecksums(directory, manifestName, entries);
    },
  };
}
