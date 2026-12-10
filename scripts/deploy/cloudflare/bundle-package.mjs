import { spawnSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { copyFile, lstat, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import {
  assertRegularFile,
  BUNDLE_FORMAT,
  BUNDLE_FRONTEND_FILES,
  BUNDLE_MANIFEST_FILE,
  BUNDLE_RELAY_FILES,
  BUNDLE_VERSION_FILE,
  BUNDLE_WASM_REQUIRED_FILES,
  bundleArchiveName,
  bundlePaths,
  bundleRootName,
  extractVerifiedBundle,
  readBundleManifest,
  readValidatedHostConfig,
  runTar,
  supportsGnuTar,
  validateCommitSha,
  validateTarListing,
  verifyPrebuiltArtifacts,
} from './bundle.mjs';
import {
  consoleConfig,
  deploymentConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
  validateReleaseVersion,
} from './configuration.mjs';
import { STATE_BINDING } from './deployment.mjs';

const SCRIPT_DIR_RELATIVE = 'scripts/deploy/cloudflare';
const HOST_DIR_RELATIVE = 'relay-rust/crates/relay-cloudflare';
const WEB_DIST_RELATIVE = 'web/dist';
const DETERMINISTIC_MTIME = 'UTC 2026-01-01';
const DRY_RUN_TIMEOUT_MS = 2 * 60 * 1000;
const DEFAULT_REPOSITORY_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');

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
  if (!['package', 'verify', 'smoke'].includes(command)) {
    throw new Error('Usage: bundle-package.mjs <package|verify|smoke> [--version <vX.Y.Z>] [--commit <sha>] [--out <dir>] [--archive <file>] [--dir <bundle-dir>]');
  }
  const { values: flags } = parseArgs({
    args: rest,
    options: {
      version: { type: 'string' },
      commit: { type: 'string' },
      out: { type: 'string' },
      archive: { type: 'string' },
      dir: { type: 'string' },
    },
    strict: true,
    allowPositionals: false,
  });
  if (command === 'package') {
    if (!flags.out?.trim()) throw new Error('Missing required --out directory.');
    const result = await packageCloudflareBundle({
      repositoryRoot: DEFAULT_REPOSITORY_ROOT,
      outDir: resolve(flags.out),
      version: flags.version,
      commitSha: flags.commit,
    });
    console.log(JSON.stringify({ event: 'cloudflare_bundle_packaged', ...result }));
  } else if (command === 'verify') {
    if (!flags.archive?.trim()) throw new Error('Missing required --archive path.');
    const extractDir = await mkdtemp(join(tmpdir(), 'windshare-cf-bundle-verify-'));
    try {
      const { bundleDir, manifest } = await extractVerifiedBundle({
        archivePath: resolve(flags.archive),
        expectedVersion: flags.version,
        expectedRevision: flags.commit ?? null,
        destinationDir: extractDir,
      });
      console.log(JSON.stringify({ event: 'cloudflare_bundle_verified', bundleDir, ...manifest }));
    } finally {
      await rm(extractDir, { recursive: true, force: true });
    }
  } else {
    if (!flags.dir?.trim()) throw new Error('Missing required --dir bundle directory.');
    const summary = await smokeExtractedBundle(resolve(flags.dir));
    console.log(JSON.stringify({ event: 'cloudflare_bundle_smoked', ...summary }));
  }
}
