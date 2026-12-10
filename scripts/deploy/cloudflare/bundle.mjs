import { spawnSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { copyFile, lstat, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  buildReleaseRecord,
  consoleConfig,
  deploymentConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELEASE_BINDING,
  RELAY_ONLY_DEPLOYMENT,
  SOURCE_RELEASE,
} from './configuration.mjs';
import { STATE_BINDING, validateHostConfig } from './deployment.mjs';

export const BUNDLE_FORMAT = 'windshare-cloudflare-bundle-v1';
export const BUNDLE_MANIFEST_FILE = 'bundle.json';
export const BUNDLE_VERSION_FILE = 'VERSION';
export const RELEASE_VERSION_PATTERN = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;
export const COMMIT_SHA_PATTERN = /^[0-9a-f]{40}$/;

const SCRIPT_DIR_RELATIVE = 'scripts/deploy/cloudflare';
const HOST_DIR_RELATIVE = 'relay-rust/crates/relay-cloudflare';
const WEB_DIST_RELATIVE = 'web/dist';
const DETERMINISTIC_MTIME = 'UTC 2026-01-01';
const TAR_TIMEOUT_MS = 2 * 60 * 1000;
const DRY_RUN_TIMEOUT_MS = 2 * 60 * 1000;
const CONTROL_CHAR_PATTERN = /[\u0000-\u001f\u007f]/;

export const BUNDLE_RUNTIME_SCRIPTS = Object.freeze([
  'bundle.mjs',
  'cloudflare.mjs',
  'configuration.mjs',
  'deployment.mjs',
  'directory-mirror.mjs',
  'directory-revision.mjs',
  'frontend-entry.mjs',
  'frontend.mjs',
  'reporting.mjs',
  'routing.mjs',
  'run.mjs',
  'turn.mjs',
  'verification.mjs',
]);

export const BUNDLE_HOST_FILES = Object.freeze([
  'wrangler.toml',
  'entry.mjs',
  'console-entry.mjs',
  'package.json',
  'package-lock.json',
]);

export const BUNDLE_WASM_REQUIRED_FILES = Object.freeze([
  'index.js',
  'index_bg.wasm',
  'package.json',
]);

export function bundleRootName(version) {
  validateReleaseVersion(version);
  return `windshare-cloudflare-${version}`;
}

export function bundleArchiveName(version) {
  return `${bundleRootName(version)}.tar.gz`;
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

export async function readBundleManifest(rootDirectory) {
  const manifestPath = join(rootDirectory, BUNDLE_MANIFEST_FILE);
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
  if (manifest?.format !== BUNDLE_FORMAT || manifest?.prebuilt !== true) {
    throw new Error(`Unsupported ${BUNDLE_MANIFEST_FILE} format.`);
  }
  validateReleaseVersion(manifest.version);
  validateCommitSha(manifest.revision);
  const expectedVersionText = `${manifest.version}\n${manifest.revision}\n`;
  const actualVersionText = (await readFile(join(rootDirectory, BUNDLE_VERSION_FILE), 'utf8')).replaceAll('\r\n', '\n');
  if (actualVersionText !== expectedVersionText) {
    throw new Error(`${BUNDLE_VERSION_FILE} does not match ${BUNDLE_MANIFEST_FILE}.`);
  }
  return {
    format: BUNDLE_FORMAT,
    version: manifest.version,
    revision: manifest.revision,
    prebuilt: true,
  };
}

export async function verifyPrebuiltArtifacts(rootDirectory, mode, { webArtifact } = {}) {
  if (mode !== FRONTEND_DEPLOYMENT) {
    const hostDir = join(rootDirectory, HOST_DIR_RELATIVE);
    for (const file of BUNDLE_HOST_FILES) {
      await assertRegularFile(join(hostDir, file), `host:${file}`);
    }
    for (const file of BUNDLE_WASM_REQUIRED_FILES) {
      await assertRegularFile(join(hostDir, 'build', file), `wasm:${file}`);
    }
  }
  if (mode !== RELAY_ONLY_DEPLOYMENT && !webArtifact) {
    await assertRegularFile(join(rootDirectory, WEB_DIST_RELATIVE, 'index.html'), 'web:index.html');
  }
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

  for (const script of BUNDLE_RUNTIME_SCRIPTS) {
    await assertRegularFile(join(srcScriptsDir, script), `script:${script}`);
  }
  for (const file of BUNDLE_HOST_FILES) {
    await assertRegularFile(join(srcHostDir, file), `host:${file}`);
  }
  for (const file of BUNDLE_WASM_REQUIRED_FILES) {
    await assertRegularFile(join(srcBuildDir, file), `wasm:${file}`);
  }
  await assertRegularFile(join(srcWebDistDir, 'index.html'), 'web:index.html');

  const stageParent = await mkdtemp(join(tmpdir(), 'windshare-cf-bundle-stage-'));
  try {
    const stageRoot = join(stageParent, rootName);
    const dstScriptsDir = join(stageRoot, SCRIPT_DIR_RELATIVE);
    const dstHostDir = join(stageRoot, HOST_DIR_RELATIVE);
    await mkdir(dstScriptsDir, { recursive: true });
    await mkdir(dstHostDir, { recursive: true });

    for (const script of BUNDLE_RUNTIME_SCRIPTS) {
      await copyFile(join(srcScriptsDir, script), join(dstScriptsDir, script));
    }
    for (const file of BUNDLE_HOST_FILES) {
      await copyFile(join(srcHostDir, file), join(dstHostDir, file));
    }
    await copyTreeRegularFiles(srcBuildDir, join(dstHostDir, 'build'), { excludeNames: new Set(['.gitignore']) });
    await copyTreeRegularFiles(srcWebDistDir, join(stageRoot, WEB_DIST_RELATIVE));

    await writeFile(join(stageRoot, BUNDLE_VERSION_FILE), `${version}\n${commitSha}\n`, 'utf8');
    await writeFile(
      join(stageRoot, BUNDLE_MANIFEST_FILE),
      JSON.stringify({ format: BUNDLE_FORMAT, version, revision: commitSha, prebuilt: true }, null, 2) + '\n',
      'utf8',
    );

    await mkdir(outDir, { recursive: true });
    const archivePath = join(outDir, archiveName);
    const tarArgs = supportsGnuTar()
      ? ['--sort=name', '--owner=0', '--group=0', '--numeric-owner', `--mtime=${DETERMINISTIC_MTIME}`, '-czf', archivePath, '-C', stageParent, rootName]
      : ['-czf', archivePath, '-C', stageParent, rootName];
    runTar(tarArgs);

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
  await verifyPrebuiltArtifacts(bundleDir, FULL_DEPLOYMENT);
  return { bundleDir, manifest };
}

export async function smokeExtractedBundle(bundleDir) {
  const manifest = await readBundleManifest(bundleDir);
  if (!manifest) throw new Error(`Expected prebuilt bundle at ${bundleDir}.`);
  await verifyPrebuiltArtifacts(bundleDir, FULL_DEPLOYMENT);

  const hostDir = join(bundleDir, HOST_DIR_RELATIVE);
  const wranglerBin = join(hostDir, 'node_modules/wrangler/bin/wrangler.js');
  await assertRegularFile(wranglerBin, 'wrangler');
  const require = createRequire(join(hostDir, 'package.json'));
  const { experimental_readRawConfig, unstable_readConfig } = require('wrangler');
  const source = { config: join(hostDir, 'wrangler.toml') };
  validateHostConfig(unstable_readConfig(source));
  const host = experimental_readRawConfig(source).rawConfig;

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
      config: deploymentConfig(host, syntheticInputs, FULL_DEPLOYMENT, syntheticState, { prebuilt: true }),
      mode: FULL_DEPLOYMENT,
    },
    {
      label: RELAY_ONLY_DEPLOYMENT,
      config: deploymentConfig(host, syntheticInputs, RELAY_ONLY_DEPLOYMENT, syntheticState, { prebuilt: true }),
      mode: RELAY_ONLY_DEPLOYMENT,
    },
    {
      label: 'console',
      config: consoleConfig(host, syntheticInputs, syntheticState),
      mode: null,
    },
    {
      label: FRONTEND_DEPLOYMENT,
      config: { ...frontendConfig(syntheticInputs), vars: { BUNDLED_DIRECTORY_REVISION: 'null' } },
      mode: FRONTEND_DEPLOYMENT,
    },
  ];

  for (const item of cases) {
    const configPath = join(hostDir, `wrangler.bundle-smoke-${randomUUID()}.json`);
    const args = ['deploy', '--dry-run', '--config', configPath, '--var', `${STATE_BINDING}:${JSON.stringify(syntheticState)}`];
    if (item.mode) {
      const release = buildReleaseRecord({ source: SOURCE_RELEASE, version: manifest.version, revision: manifest.revision, mode: item.mode });
      args.push('--var', `${RELEASE_BINDING}:${JSON.stringify(release)}`);
    }
    try {
      await writeFile(configPath, JSON.stringify(item.config), { flag: 'wx' });
      const result = spawnSync(process.execPath, [wranglerBin, ...args], {
        cwd: hostDir,
        encoding: 'utf8',
        timeout: DRY_RUN_TIMEOUT_MS,
        windowsHide: true,
        env: isolatedEnv,
      });
      if (result.error || result.status !== 0) {
        throw new Error(`Wrangler dry-run failed for ${item.label}: ${result.stderr || result.stdout || result.error?.message}`);
      }
    } finally {
      await rm(configPath, { force: true });
    }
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
  const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
  if (command === 'package') {
    const result = await packageCloudflareBundle({
      repositoryRoot,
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
    const summary = await smokeExtractedBundle(resolve(flags.dir ?? repositoryRoot));
    console.log(JSON.stringify({ event: 'cloudflare_bundle_smoked', ...summary }));
  } else {
    throw new Error('Usage: bundle.mjs <package|verify|smoke> [--version <vX.Y.Z>] [--commit <sha>] [--out <dir>] [--archive <file>] [--dir <bundle-dir>]');
  }
}
