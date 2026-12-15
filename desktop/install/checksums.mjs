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

export async function verifyArtifactChecksum(path, manifestName) {
  const filename = basename(path);
  const checksumPath = manifestName ? join(dirname(path), manifestName) : path + '.sha256';
  const content = await readFile(checksumPath, 'utf8');
  let expected = content.trim();
  if (manifestName) {
    // A reused output directory may contain stale sidecars. Only trust the configured source.
    const entries = content.split(/\r?\n/u).filter(line => line.length > 0).map(line => {
      const match = /^([a-f0-9]{64})  (.+)$/u.exec(line);
      if (!match) throw new Error(`Malformed checksum entry in ${manifestName}`);
      return { hash: match[1], filename: match[2] };
    });
    const matches = entries.filter(entry => entry.filename === filename);
    if (matches.length !== 1) throw new Error(`Expected one checksum for ${filename} in ${manifestName}`);
    expected = matches[0].hash;
  }
  if (expected !== await sha256File(path)) throw new Error(`Checksum mismatch: ${filename}`);
  return { hash: expected, filename };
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
