import { spawnSync } from 'node:child_process';
import { lstat, mkdir, readFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { join, resolve } from 'node:path';
import {
  FRONTEND_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
  validateReleaseVersion,
} from './configuration.mjs';
import { validateHostConfig } from './deployment.mjs';

export const BUNDLE_FORMAT = 'windshare-cloudflare-bundle-v1';
export const BUNDLE_MANIFEST_FILE = 'manifest.json';
export const BUNDLE_VERSION_FILE = 'VERSION';
export const COMMIT_SHA_PATTERN = /^[0-9a-f]{40}$/;

const WEB_DIST_RELATIVE = 'web/dist';
const BUNDLE_RELAY_DIR = 'relay';
const BUNDLE_FRONTEND_DIR = 'frontend';
const BUNDLE_WEB_DIR = 'web';
const TAR_TIMEOUT_MS = 2 * 60 * 1000;
const CONTROL_CHAR_PATTERN = /[\u0000-\u001f\u007f]/;

// Release bundles carry passive Cloudflare Worker payloads only. Deployer
// scripts and package-lock.json stay in the fork so Admin secrets never flow
// into remotely downloaded code or npm lifecycle scripts.
export const BUNDLE_RELAY_FILES = Object.freeze([
  'wrangler.toml',
  'entry.mjs',
  'console-entry.mjs',
]);

export const BUNDLE_FRONTEND_FILES = Object.freeze([
  'frontend-entry.mjs',
  'directory-mirror.mjs',
  'directory-revision.mjs',
]);

export const BUNDLE_WASM_REQUIRED_FILES = Object.freeze([
  'index.js',
  'index_bg.wasm',
  'package.json',
]);

const RELAY_FILE_SET = new Set(BUNDLE_RELAY_FILES);
const FRONTEND_FILE_SET = new Set(BUNDLE_FRONTEND_FILES);
const FORBIDDEN_ARCHIVE_SEGMENTS = new Set(['node_modules', 'package-lock.json']);

export function bundleRootName(version) {
  validateReleaseVersion(version);
  return `windshare-cloudflare-${version}`;
}

export function bundleArchiveName(version) {
  return `${bundleRootName(version)}.tar.gz`;
}

export function bundlePaths(bundleDir) {
  const root = resolve(bundleDir);
  const relayDir = join(root, BUNDLE_RELAY_DIR);
  const frontendDir = join(root, BUNDLE_FRONTEND_DIR);
  return {
    root,
    relayDir,
    wranglerConfig: join(relayDir, 'wrangler.toml'),
    relayEntry: join(relayDir, 'entry.mjs'),
    consoleEntry: join(relayDir, 'console-entry.mjs'),
    wasmBuildDir: join(relayDir, 'build'),
    frontendDir,
    frontendEntry: join(frontendDir, 'frontend-entry.mjs'),
    webDistDir: join(root, WEB_DIST_RELATIVE),
  };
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

export async function verifyPrebuiltArtifacts(bundleDir, mode = null) {
  const paths = bundlePaths(bundleDir);
  if (mode === null || mode !== FRONTEND_DEPLOYMENT) {
    for (const file of BUNDLE_RELAY_FILES) {
      await assertRegularFile(join(paths.relayDir, file), `relay:${file}`);
    }
    for (const file of BUNDLE_WASM_REQUIRED_FILES) {
      await assertRegularFile(join(paths.wasmBuildDir, file), `wasm:${file}`);
    }
  }
  if (mode === null || mode === FRONTEND_DEPLOYMENT) {
    for (const file of BUNDLE_FRONTEND_FILES) {
      await assertRegularFile(join(paths.frontendDir, file), `frontend:${file}`);
    }
  }
  if (mode === null || mode !== RELAY_ONLY_DEPLOYMENT) {
    await assertRegularFile(join(paths.webDistDir, 'index.html'), 'web:index.html');
  }
}

export function readValidatedHostConfig({ configPath, hostDirectory, prebuilt = false }) {
  // Load Wrangler lazily so pre-`npm ci` preflight and archive checks remain zero-dependency.
  const require = createRequire(join(hostDirectory, 'package.json'));
  const { experimental_readRawConfig, unstable_readConfig } = require('wrangler');
  const source = { config: configPath };
  validateHostConfig(unstable_readConfig(source), { prebuilt });
  const rawConfig = experimental_readRawConfig(source).rawConfig;
  if (prebuilt && Object.hasOwn(rawConfig, 'build')) {
    throw new Error('Prebuilt bundle wrangler.toml cannot define a build section.');
  }
  return rawConfig;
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

function validatePassiveArchiveEntry(segments, typeChar, rawName) {
  if (segments.length === 1) {
    if (typeChar !== 'd') throw new Error(`Expected archive root directory for ${rawName}`);
    return;
  }
  if (segments.some(segment => FORBIDDEN_ARCHIVE_SEGMENTS.has(segment))) {
    throw new Error(`Forbidden entry inside passive Cloudflare bundle: ${rawName}`);
  }
  const section = segments[1];
  if (section === BUNDLE_VERSION_FILE || section === BUNDLE_MANIFEST_FILE) {
    if (segments.length !== 2 || typeChar !== '-') {
      throw new Error(`Unexpected metadata entry in passive Cloudflare bundle: ${rawName}`);
    }
    return;
  }
  if (section === BUNDLE_RELAY_DIR) {
    if (segments.length === 2) {
      if (typeChar !== 'd') throw new Error(`Expected directory for ${rawName}`);
      return;
    }
    if (segments[2] === 'build') {
      if (segments.length === 3 && typeChar !== 'd') throw new Error(`Expected directory for ${rawName}`);
      return;
    }
    if (segments.length === 3 && RELAY_FILE_SET.has(segments[2]) && typeChar === '-') return;
    throw new Error(`Unexpected relay entry in passive Cloudflare bundle: ${rawName}`);
  }
  if (section === BUNDLE_FRONTEND_DIR) {
    if (segments.length === 2) {
      if (typeChar !== 'd') throw new Error(`Expected directory for ${rawName}`);
      return;
    }
    if (segments.length === 3 && FRONTEND_FILE_SET.has(segments[2]) && typeChar === '-') return;
    throw new Error(`Unexpected frontend entry in passive Cloudflare bundle: ${rawName}`);
  }
  if (section === BUNDLE_WEB_DIR) {
    if (segments.length === 2) {
      if (typeChar !== 'd') throw new Error(`Expected directory for ${rawName}`);
      return;
    }
    if (segments[2] === 'dist') {
      if (segments.length === 3 && typeChar !== 'd') throw new Error(`Expected directory for ${rawName}`);
      return;
    }
    throw new Error(`Unexpected web entry in passive Cloudflare bundle: ${rawName}`);
  }
  throw new Error(`Unexpected top-level entry in passive Cloudflare bundle: ${rawName}`);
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
    validatePassiveArchiveEntry(segments, typeChar, rawName);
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
  await verifyPrebuiltArtifacts(bundleDir);
  return { bundleDir, manifest };
}
