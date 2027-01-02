import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { lstat, mkdir, readFile } from 'node:fs/promises';
import { join } from 'node:path';
import {
  BUNDLE_MANIFEST_FILE,
  FRONTEND_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
  validateReleaseVersion,
} from '../configuration.mjs';

export const BUNDLE_FORMAT = 'windshare-cloudflare-bundle-v1';
export { BUNDLE_MANIFEST_FILE };
export const BUNDLE_VERSION_FILE = 'VERSION';
export const COMMIT_SHA_PATTERN = /^[0-9a-f]{40}$/;

export const SCRIPT_DIR_RELATIVE = 'scripts/deploy/cloudflare';
export const HOST_DIR_RELATIVE = 'relay-rust/crates/relay-cloudflare';
export const WEB_DIST_RELATIVE = 'web/dist';

// Outer fork-to-bundle ABI: a fork's workflow only depends on the entrypoint
// script (`run.mjs` and `run.mjs --validate`) and pinned Wrangler lockfile
// inside an SLSA-attested bundle, so internal module reorganizations and
// validation rule updates never require forks to sync before upgrading.
export const BUNDLE_ENTRYPOINT_SCRIPT = `${SCRIPT_DIR_RELATIVE}/run.mjs`;
export const BUNDLE_HOST_PACKAGE_JSON = `${HOST_DIR_RELATIVE}/package.json`;
export const BUNDLE_HOST_LOCKFILE = `${HOST_DIR_RELATIVE}/package-lock.json`;

// Same-version runtime payload packaged into each self-contained release bundle
// so Worker code, wrangler.toml, deployer scripts, and Wrangler evolve atomically.
export const BUNDLE_RUNTIME_SCRIPTS = Object.freeze([
  'cloudflare.mjs',
  'configuration.mjs',
  'deployment.mjs',
  'frontend.mjs',
  'preflight.mjs',
  'publication.mjs',
  'reporting.mjs',
  'routing.mjs',
  'run.mjs',
  'turn.mjs',
  'verification.mjs',
  'release/bundle.mjs',
  'worker/directory-mirror.mjs',
  'worker/directory-revision.mjs',
  'worker/frontend-entry.mjs',
]);

export const BUNDLE_HOST_FILES = Object.freeze([
  `${HOST_DIR_RELATIVE}/wrangler.toml`,
  BUNDLE_HOST_PACKAGE_JSON,
  BUNDLE_HOST_LOCKFILE,
  `${HOST_DIR_RELATIVE}/entry.mjs`,
  `${HOST_DIR_RELATIVE}/console-entry.mjs`,
  'relay-rust/crates/pairing-cloudflare/object.mjs',
  'relay-rust/crates/pairing-cloudflare/storage.mjs',
]);

export const BUNDLE_WASM_REQUIRED_FILES = Object.freeze([
  'index.js',
  'index_bg.wasm',
  'package.json',
]);

const TAR_TIMEOUT_MS = 2 * 60 * 1000;
const CONTROL_CHAR_PATTERN = /[\u0000-\u001f\u007f]/;
const FORBIDDEN_ARCHIVE_SEGMENTS = new Set(['node_modules']);

export function bundleRootName(version) {
  validateReleaseVersion(version);
  return `windshare-cloudflare-${version}`;
}

export function bundleArchiveName(version) {
  return `${bundleRootName(version)}.tar.gz`;
}

export function validateCommitSha(commitSha) {
  if (typeof commitSha !== 'string' || !COMMIT_SHA_PATTERN.test(commitSha)) {
    throw new Error(`Invalid commit SHA ${JSON.stringify(commitSha)} (expected 40 lowercase hex characters).`);
  }
  return commitSha;
}

export async function assertRegularFile(filePath, label) {
  let info;
  try {
    info = await lstat(filePath);
  } catch (error) {
    if (error.code === 'ENOENT') throw new Error(`Missing required bundle file (${label}): ${filePath}`);
    throw error;
  }
  if (info.isSymbolicLink() || !info.isFile()) {
    throw new Error(`Bundle entry must be a regular file (${label}): ${filePath}`);
  }
}

export async function sha256File(filePath) {
  const bytes = await readFile(filePath);
  return createHash('sha256').update(bytes).digest('hex');
}

export async function readBundleManifest(bundleDir) {
  const manifestPath = join(bundleDir, BUNDLE_MANIFEST_FILE);
  let raw;
  try {
    raw = await readFile(manifestPath, 'utf8');
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
  let manifest;
  try {
    manifest = JSON.parse(raw);
  } catch {
    throw new Error(`Invalid ${BUNDLE_MANIFEST_FILE} JSON.`);
  }
  if (manifest?.format !== BUNDLE_FORMAT) {
    throw new Error(
      `Unsupported ${BUNDLE_MANIFEST_FILE} format (${JSON.stringify(manifest?.format)}); ` +
      'sync your fork with upstream before deploying this release.',
    );
  }
  validateReleaseVersion(manifest.version);
  validateCommitSha(manifest.revision);
  const expectedVersionText = `${manifest.version}\n${manifest.revision}\n`;
  const actualVersionText = (await readFile(join(bundleDir, BUNDLE_VERSION_FILE), 'utf8')).replaceAll('\r\n', '\n');
  if (actualVersionText !== expectedVersionText) {
    throw new Error(`${BUNDLE_VERSION_FILE} does not match ${BUNDLE_MANIFEST_FILE}.`);
  }
  return {
    format: BUNDLE_FORMAT,
    version: manifest.version,
    revision: manifest.revision,
  };
}

export async function verifyBundleEntrypoints(bundleDir) {
  await assertRegularFile(join(bundleDir, BUNDLE_ENTRYPOINT_SCRIPT), 'entrypoint:run.mjs');
  await assertRegularFile(join(bundleDir, BUNDLE_HOST_PACKAGE_JSON), 'host:package.json');
  await assertRegularFile(join(bundleDir, BUNDLE_HOST_LOCKFILE), 'host:package-lock.json');
}

export async function verifyPrebuiltArtifacts(bundleDir, mode = null) {
  const scriptDir = join(bundleDir, SCRIPT_DIR_RELATIVE);
  for (const file of BUNDLE_RUNTIME_SCRIPTS) {
    await assertRegularFile(join(scriptDir, file), `script:${file}`);
  }
  const hostDir = join(bundleDir, HOST_DIR_RELATIVE);
  if (mode === null || mode !== FRONTEND_DEPLOYMENT) {
    for (const file of BUNDLE_HOST_FILES) {
      await assertRegularFile(join(bundleDir, file), `host:${file}`);
    }
    for (const file of BUNDLE_WASM_REQUIRED_FILES) {
      await assertRegularFile(join(hostDir, 'build', file), `wasm:${file}`);
    }
  } else {
    await assertRegularFile(join(hostDir, 'package.json'), 'host:package.json');
    await assertRegularFile(join(hostDir, 'package-lock.json'), 'host:package-lock.json');
  }
  if (mode === null || mode !== RELAY_ONLY_DEPLOYMENT) {
    await assertRegularFile(join(bundleDir, WEB_DIST_RELATIVE, 'index.html'), 'web:index.html');
  }
}

let cachedGnuTar;
export function supportsGnuTar() {
  if (cachedGnuTar !== undefined) return cachedGnuTar;
  const result = spawnSync('tar', ['--version'], { encoding: 'utf8', timeout: 10_000, windowsHide: true });
  cachedGnuTar = !result.error && result.status === 0 && (result.stdout ?? '').includes('GNU tar');
  return cachedGnuTar;
}

export function runTar(args, options = {}) {
  const tarArgs = supportsGnuTar() ? ['--force-local', ...args] : args;
  const result = spawnSync('tar', tarArgs, {
    encoding: 'utf8',
    timeout: TAR_TIMEOUT_MS,
    windowsHide: true,
    ...options,
  });
  if (result.error || result.status !== 0) {
    const detail = result.error?.message || result.stderr?.trim() || `exit ${result.status ?? 'unavailable'}`;
    throw new Error(`tar ${args[0] ?? ''} failed: ${detail}`);
  }
  return result.stdout ?? '';
}

export function validateTarListing(namesOutput, verboseOutput, expectedRoot) {
  const names = namesOutput.split(/\r?\n/).filter(line => line.length > 0);
  const verboseLines = verboseOutput.split(/\r?\n/).filter(line => line.length > 0);
  if (names.length === 0) {
    throw new Error('Cloudflare bundle archive is empty.');
  }
  if (names.length !== verboseLines.length) {
    throw new Error(`Archive listing mismatch: ${names.length} names vs ${verboseLines.length} verbose entries.`);
  }
  for (let index = 0; index < names.length; index += 1) {
    const rawName = names[index];
    const verbose = verboseLines[index];
    const typeChar = verbose[0];
    // Reject symlinks (l), hardlinks (h), devices, and FIFOs before extraction.
    if (typeChar !== '-' && typeChar !== 'd') {
      throw new Error(`Unsafe archive entry type '${typeChar}' for ${rawName}`);
    }
    if (CONTROL_CHAR_PATTERN.test(rawName) || rawName.startsWith('/') || rawName.includes('\\')) {
      throw new Error(`Unsafe archive path: ${rawName}`);
    }
    const normalized = rawName.endsWith('/') ? rawName.slice(0, -1) : rawName;
    const segments = normalized.split('/');
    if (segments.some(segment => segment === '' || segment === '.' || segment === '..')) {
      throw new Error(`Archive path traversal rejected: ${rawName}`);
    }
    if (segments[0] !== expectedRoot) {
      throw new Error(`Archive entry escaped expected root ${expectedRoot}: ${rawName}`);
    }
    if (segments.length === 1 && typeChar !== 'd') {
      throw new Error(`Expected archive root directory for ${rawName}`);
    }
    if (segments.some(segment => FORBIDDEN_ARCHIVE_SEGMENTS.has(segment))) {
      throw new Error(`Forbidden entry inside Cloudflare bundle: ${rawName}`);
    }
  }
  return names;
}

export async function extractVerifiedBundle({ archivePath, expectedVersion, expectedRevision = null, destinationDir }) {
  const rootName = bundleRootName(expectedVersion);
  const namesOut = runTar(['-tzf', archivePath]);
  const verboseOut = runTar(['-tvzf', archivePath]);
  validateTarListing(namesOut, verboseOut, rootName);

  await mkdir(destinationDir, { recursive: true });
  runTar(['-xzf', archivePath, '-C', destinationDir]);

  const bundleDir = join(destinationDir, rootName);
  const manifest = await readBundleManifest(bundleDir);
  if (!manifest) {
    throw new Error(`Extracted archive is missing ${BUNDLE_MANIFEST_FILE}.`);
  }
  if (manifest.version !== expectedVersion) {
    throw new Error(`Bundle version mismatch: expected ${expectedVersion}, got ${manifest.version}.`);
  }
  if (expectedRevision && manifest.revision !== expectedRevision) {
    throw new Error(`Bundle revision mismatch: expected ${expectedRevision}, got ${manifest.revision}.`);
  }
  await verifyBundleEntrypoints(bundleDir);
  const lockSha256 = await sha256File(join(bundleDir, BUNDLE_HOST_LOCKFILE));
  return { bundleDir, manifest, lockSha256 };
}
