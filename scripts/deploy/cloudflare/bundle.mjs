import { spawnSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { copyFile, lstat, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  consoleConfig,
  deploymentConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
} from './configuration.mjs';
import { STATE_BINDING, validateHostConfig } from './deployment.mjs';

export const BUNDLE_FORMAT = 'windshare-cloudflare-bundle-v1';
export const BUNDLE_MANIFEST_FILE = 'manifest.json';
export const BUNDLE_VERSION_FILE = 'VERSION';
export const RELEASE_VERSION_PATTERN = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;
export const COMMIT_SHA_PATTERN = /^[0-9a-f]{40}$/;

const SCRIPT_DIR_RELATIVE = 'scripts/deploy/cloudflare';
const HOST_DIR_RELATIVE = 'relay-rust/crates/relay-cloudflare';
const WEB_DIST_RELATIVE = 'web/dist';
const BUNDLE_RELAY_DIR = 'relay';
const BUNDLE_FRONTEND_DIR = 'frontend';
const BUNDLE_WEB_DIR = 'web';
const DETERMINISTIC_MTIME = 'UTC 2026-01-01';
const TAR_TIMEOUT_MS = 2 * 60 * 1000;
const DRY_RUN_TIMEOUT_MS = 2 * 60 * 1000;
const CONTROL_CHAR_PATTERN = /[\u0000-\u001f\u007f]/;
const DEFAULT_REPOSITORY_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');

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

export function validateReleaseVersion(version) {
  if (typeof version !== 'string' || !RELEASE_VERSION_PATTERN.test(version)) {
    throw new Error(`Invalid release version ${JSON.stringify(version)} (expected vX.Y.Z without leading zeroes).`);
  }
  return version;
}

export function validateCommitSha(commitSha) {
  if (typeof commitSha !== 'string' || !COMMIT_SHA_PATTERN.test(commitSha)) {
    throw new Error(`Invalid commit SHA ${JSON.stringify(commitSha)} (expected 40 lowercase hex characters).`);
  }
  return commitSha;
}

export function stripWranglerBuildSection(tomlText) {
  const lines = tomlText.replaceAll('\r\n', '\n').split('\n');
  const output = [];
  let inBuildSection = false;
  let currentTable = '';
  for (const line of lines) {
    const trimmed = line.trim();
    const sectionMatch = trimmed.match(/^\[{1,2}\s*([^\]]+?)\s*\]{1,2}(?:\s*#.*)?$/);
    if (sectionMatch) {
      currentTable = sectionMatch[1].trim();
      inBuildSection = currentTable === 'build' || currentTable.startsWith('build.');
      if (inBuildSection) continue;
    }
    if (inBuildSection) continue;
    if (!currentTable && /^build(?:\.[A-Za-z0-9_-]+)?\s*=/.test(trimmed)) {
      throw new Error('Top-level inline build configuration in wrangler.toml is not supported.');
    }
    output.push(line);
  }
  return output.join('\n').replace(/\n{3,}/g, '\n\n');
}

async function assertRegularFile(filePath, label) {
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

async function copyTreeRegularFiles(sourceDir, destinationDir, { excludeNames = new Set() } = {}) {
  await mkdir(destinationDir, { recursive: true });
  const entries = (await readdir(sourceDir, { withFileTypes: true })).sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  for (const entry of entries) {
    if (excludeNames.has(entry.name)) continue;
    const srcPath = join(sourceDir, entry.name);
    const dstPath = join(destinationDir, entry.name);
    const info = await lstat(srcPath);
    if (info.isSymbolicLink()) {
      throw new Error(`Refusing to package symlink into Cloudflare bundle: ${srcPath}`);
    }
    if (info.isDirectory()) {
      await copyTreeRegularFiles(srcPath, dstPath, { excludeNames });
    } else if (info.isFile()) {
      await copyFile(srcPath, dstPath);
    } else {
      throw new Error(`Refusing to package non-regular entry into Cloudflare bundle: ${srcPath}`);
    }
  }
}

function runTar(args, options = {}) {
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

let cachedGnuTar;
function supportsGnuTar() {
  if (cachedGnuTar !== undefined) return cachedGnuTar;
  const result = spawnSync('tar', ['--version'], { encoding: 'utf8', timeout: 10_000, windowsHide: true });
  cachedGnuTar = !result.error && result.status === 0 && (result.stdout ?? '').includes('GNU tar');
  return cachedGnuTar;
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

export async function sha256File(filePath) {
  const bytes = await readFile(filePath);
  return createHash('sha256').update(bytes).digest('hex');
}

export async function packageCloudflareBundle({ repositoryRoot, outDir, version, commitSha }) {
  validateReleaseVersion(version);
  validateCommitSha(commitSha);
  const rootName = bundleRootName(version);
  const archiveName = bundleArchiveName(version);

  const srcScriptsDir = join(repositoryRoot, SCRIPT_DIR_RELATIVE);
  const srcHostDir = join(repositoryRoot, HOST_DIR_RELATIVE);
  const srcBuildDir = join(srcHostDir, 'build');
  const srcWebDistDir = join(repositoryRoot, WEB_DIST_RELATIVE);

  for (const file of BUNDLE_RELAY_FILES) {
    await assertRegularFile(join(srcHostDir, file), `relay:${file}`);
  }
  for (const file of BUNDLE_FRONTEND_FILES) {
    await assertRegularFile(join(srcScriptsDir, file), `frontend:${file}`);
  }
  for (const file of BUNDLE_WASM_REQUIRED_FILES) {
    await assertRegularFile(join(srcBuildDir, file), `wasm:${file}`);
  }
  await assertRegularFile(join(srcWebDistDir, 'index.html'), 'web:index.html');

  const stageParent = await mkdtemp(join(tmpdir(), 'windshare-cf-bundle-stage-'));
  try {
    const stageRoot = join(stageParent, rootName);
    const paths = bundlePaths(stageRoot);
    await mkdir(paths.relayDir, { recursive: true });
    await mkdir(paths.frontendDir, { recursive: true });

    const passiveWranglerToml = stripWranglerBuildSection(await readFile(join(srcHostDir, 'wrangler.toml'), 'utf8'));
    await writeFile(paths.wranglerConfig, passiveWranglerToml, 'utf8');
    for (const file of BUNDLE_RELAY_FILES) {
      if (file === 'wrangler.toml') continue;
      await copyFile(join(srcHostDir, file), join(paths.relayDir, file));
    }
    for (const file of BUNDLE_FRONTEND_FILES) {
      await copyFile(join(srcScriptsDir, file), join(paths.frontendDir, file));
    }
    await copyTreeRegularFiles(srcBuildDir, paths.wasmBuildDir, { excludeNames: new Set(['.gitignore']) });
    await copyTreeRegularFiles(srcWebDistDir, paths.webDistDir);

    await writeFile(join(stageRoot, BUNDLE_VERSION_FILE), `${version}\n${commitSha}\n`, 'utf8');
    await writeFile(
      join(stageRoot, BUNDLE_MANIFEST_FILE),
      JSON.stringify({ format: BUNDLE_FORMAT, version, revision: commitSha }, null, 2) + '\n',
      'utf8',
    );

    await mkdir(outDir, { recursive: true });
    const archivePath = join(outDir, archiveName);
    const tarArgs = supportsGnuTar()
      ? ['--sort=name', '--owner=0', '--group=0', '--numeric-owner', `--mtime=${DETERMINISTIC_MTIME}`, '-czf', archivePath, '-C', stageParent, rootName]
      : ['-czf', archivePath, '-C', stageParent, rootName];
    runTar(tarArgs, { env: { ...process.env, GZIP: '-n' } });

    const namesOut = runTar(['-tzf', archivePath]);
    const verboseOut = runTar(['-tvzf', archivePath]);
    validateTarListing(namesOut, verboseOut, rootName);

    const sha256 = await sha256File(archivePath);
    const checksumsPath = join(outDir, 'SHA256SUMS-cloudflare');
    await writeFile(checksumsPath, `${sha256}  ${archiveName}\n`, 'utf8');
    return { archiveName, archivePath, sha256, checksumsPath };
  } finally {
    await rm(stageParent, { recursive: true, force: true });
  }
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

export async function smokeExtractedBundle(
  bundleDir,
  { hostDirectory = join(DEFAULT_REPOSITORY_ROOT, HOST_DIR_RELATIVE) } = {},
) {
  const manifest = await readBundleManifest(bundleDir);
  if (!manifest) throw new Error(`Expected prebuilt bundle at ${bundleDir}.`);
  await verifyPrebuiltArtifacts(bundleDir);

  const paths = bundlePaths(bundleDir);
  const wranglerBin = join(hostDirectory, 'node_modules/wrangler/bin/wrangler.js');
  await assertRegularFile(wranglerBin, 'wrangler');
  const host = readValidatedHostConfig({ configPath: paths.wranglerConfig, hostDirectory, prebuilt: true });

  const syntheticInputs = {
    accountId: 'a'.repeat(32),
    workerName: 'windshare-bundle-smoke',
    route: { kind: 'workers-dev' },
  };
  const syntheticState = {
    format: 'windshare-cloudflare-deployment-v2',
    deploymentId: '00000000-0000-0000-0000-000000000000',
    accountId: syntheticInputs.accountId,
    workerName: syntheticInputs.workerName,
    route: syntheticInputs.route,
    endpoint: 'https://windshare-bundle-smoke.example.workers.dev',
    consoleEndpoint: 'https://windshare-bundle-smoke-console.example.workers.dev',
  };

  // Clear PATH so Wrangler cannot shell out to worker-build, cargo, or pnpm.
  const isolatedEnv = {
    ...process.env,
    CI: 'true',
    PATH: '',
    WRANGLER_SEND_METRICS: 'false',
    WRANGLER_WRITE_LOGS: 'false',
  };
  const cases = [
    {
      label: FULL_DEPLOYMENT,
      config: deploymentConfig(host, syntheticInputs, FULL_DEPLOYMENT, syntheticState, {
        prebuilt: true,
        main: paths.relayEntry,
        assetsDirectory: paths.webDistDir,
      }),
    },
    {
      label: RELAY_ONLY_DEPLOYMENT,
      config: deploymentConfig(host, syntheticInputs, RELAY_ONLY_DEPLOYMENT, syntheticState, {
        prebuilt: true,
        main: paths.relayEntry,
      }),
    },
    {
      label: 'console',
      config: consoleConfig(host, syntheticInputs, syntheticState, { main: paths.consoleEntry }),
    },
    {
      label: FRONTEND_DEPLOYMENT,
      config: {
        ...frontendConfig(syntheticInputs, paths.webDistDir, { main: paths.frontendEntry }),
        vars: { BUNDLED_DIRECTORY_REVISION: 'null' },
      },
    },
  ];

  const configDir = await mkdtemp(join(tmpdir(), 'windshare-cf-smoke-cfg-'));
  try {
    for (const item of cases) {
      const configPath = join(configDir, `wrangler.bundle-smoke-${randomUUID()}.json`);
      const args = ['deploy', '--dry-run', '--config', configPath, '--var', `${STATE_BINDING}:${JSON.stringify(syntheticState)}`];
      await writeFile(configPath, JSON.stringify(item.config), { flag: 'wx' });
      const result = spawnSync(process.execPath, [wranglerBin, ...args], {
        cwd: hostDirectory,
        encoding: 'utf8',
        timeout: DRY_RUN_TIMEOUT_MS,
        windowsHide: true,
        env: isolatedEnv,
      });
      if (result.error || result.status !== 0) {
        throw new Error(`Wrangler dry-run failed for ${item.label}: ${result.stderr || result.stdout || result.error?.message}`);
      }
    }
  } finally {
    await rm(configDir, { recursive: true, force: true });
  }
  return { version: manifest.version, revision: manifest.revision, verified: cases.map(item => item.label) };
}

function parseFlags(argv) {
  const flags = {};
  for (let index = 0; index < argv.length; index += 1) {
    const key = argv[index];
    if (!key.startsWith('--')) throw new Error(`Unexpected positional argument: ${key}`);
    const value = argv[index + 1];
    if (value === undefined || value.startsWith('--')) throw new Error(`Missing value for ${key}`);
    flags[key.slice(2)] = value;
    index += 1;
  }
  return flags;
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
  const [command, ...rest] = process.argv.slice(2);
  const flags = parseFlags(rest);
  if (command === 'package') {
    const result = await packageCloudflareBundle({
      repositoryRoot: DEFAULT_REPOSITORY_ROOT,
      outDir: resolve(flags.out ?? ''),
      version: flags.version,
      commitSha: flags.commit,
    });
    console.log(JSON.stringify({ event: 'cloudflare_bundle_packaged', ...result }));
  } else if (command === 'verify') {
    const extractDir = await mkdtemp(join(tmpdir(), 'windshare-cf-bundle-verify-'));
    try {
      const { bundleDir, manifest } = await extractVerifiedBundle({
        archivePath: resolve(flags.archive ?? ''),
        expectedVersion: flags.version,
        expectedRevision: flags.commit ?? null,
        destinationDir: extractDir,
      });
      console.log(JSON.stringify({ event: 'cloudflare_bundle_verified', bundleDir, ...manifest }));
    } finally {
      await rm(extractDir, { recursive: true, force: true });
    }
  } else if (command === 'smoke') {
    const summary = await smokeExtractedBundle(resolve(flags.dir ?? DEFAULT_REPOSITORY_ROOT));
    console.log(JSON.stringify({ event: 'cloudflare_bundle_smoked', ...summary }));
  } else {
    throw new Error('Usage: bundle.mjs <package|verify|smoke> [--version <vX.Y.Z>] [--commit <sha>] [--out <dir>] [--archive <file>] [--dir <bundle-dir>]');
  }
}
