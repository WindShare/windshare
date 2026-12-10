import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { copyFile, lstat, mkdir, mkdtemp, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import {
  assertRegularFile,
  BUNDLE_ENTRYPOINT_SCRIPT,
  BUNDLE_FORMAT,
  BUNDLE_HOST_FILES,
  BUNDLE_MANIFEST_FILE,
  BUNDLE_RUNTIME_SCRIPTS,
  BUNDLE_VERSION_FILE,
  BUNDLE_WASM_REQUIRED_FILES,
  bundleArchiveName,
  bundleRootName,
  extractVerifiedBundle,
  HOST_DIR_RELATIVE,
  readBundleManifest,
  runTar,
  SCRIPT_DIR_RELATIVE,
  sha256File,
  supportsGnuTar,
  validateCommitSha,
  validateTarListing,
  verifyPrebuiltArtifacts,
  WEB_DIST_RELATIVE,
} from './bundle.mjs';
import { isolatedChildEnv } from './child-env.mjs';
import {
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
  validateReleaseVersion,
} from '../configuration.mjs';

const DETERMINISTIC_MTIME = 'UTC 2026-01-01';
const DRY_RUN_TIMEOUT_MS = 2 * 60 * 1000;
const DEFAULT_REPOSITORY_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../..');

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

export async function packageCloudflareBundle({ repositoryRoot, outDir, version, commitSha }) {
  validateReleaseVersion(version);
  validateCommitSha(commitSha);
  const rootName = bundleRootName(version);
  const archiveName = bundleArchiveName(version);

  const srcScriptDir = join(repositoryRoot, SCRIPT_DIR_RELATIVE);
  const srcHostDir = join(repositoryRoot, HOST_DIR_RELATIVE);
  const srcBuildDir = join(srcHostDir, 'build');
  const srcWebDistDir = join(repositoryRoot, WEB_DIST_RELATIVE);

  for (const file of BUNDLE_RUNTIME_SCRIPTS) {
    await assertRegularFile(join(srcScriptDir, file), `script:${file}`);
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
    const dstScriptDir = join(stageRoot, SCRIPT_DIR_RELATIVE);
    const dstHostDir = join(stageRoot, HOST_DIR_RELATIVE);
    const dstBuildDir = join(dstHostDir, 'build');
    const dstWebDistDir = join(stageRoot, WEB_DIST_RELATIVE);

    await mkdir(dstScriptDir, { recursive: true });
    await mkdir(dstHostDir, { recursive: true });

    for (const file of BUNDLE_RUNTIME_SCRIPTS) {
      const dstPath = join(dstScriptDir, file);
      await mkdir(dirname(dstPath), { recursive: true });
      await copyFile(join(srcScriptDir, file), dstPath);
    }
    for (const file of BUNDLE_HOST_FILES) {
      await copyFile(join(srcHostDir, file), join(dstHostDir, file));
    }
    await copyTreeRegularFiles(srcBuildDir, dstBuildDir, { excludeNames: new Set(['.gitignore']) });
    await copyTreeRegularFiles(srcWebDistDir, dstWebDistDir);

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

export async function smokeExtractedBundle(bundleDir) {
  const root = resolve(bundleDir);
  const manifest = await readBundleManifest(root);
  if (!manifest) throw new Error(`Expected prebuilt bundle at ${root}.`);
  await verifyPrebuiltArtifacts(root);

  const bundleHostDir = join(root, HOST_DIR_RELATIVE);
  const bundleScriptDir = join(root, SCRIPT_DIR_RELATIVE);
  const bundleRunScript = join(root, BUNDLE_ENTRYPOINT_SCRIPT);
  const wranglerBin = join(bundleHostDir, 'node_modules/wrangler/bin/wrangler.js');
  await assertRegularFile(wranglerBin, 'wrangler');

  // Exercise the extracted bundle's own configuration, host validation, and
  // entrypoint modules so packaging verifies the shipped atomic unit directly.
  const bundleConfig = await import(pathToFileURL(join(bundleScriptDir, 'configuration.mjs')).href);
  const bundleDeployment = await import(pathToFileURL(join(bundleScriptDir, 'deployment.mjs')).href);
  const host = bundleDeployment.readValidatedHostConfig(bundleHostDir);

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

  // Clear PATH so neither validation nor Wrangler can shell out to worker-build, cargo, or pnpm.
  const isolatedEnv = isolatedChildEnv({
    CI: 'true',
    PATH: '',
    WRANGLER_SEND_METRICS: 'false',
    WRANGLER_WRITE_LOGS: 'false',
  });
  const validateBaseEnv = {
    ...isolatedEnv,
    CLOUDFLARE_API_TOKEN: 'cf-smoke-token',
    CLOUDFLARE_ACCOUNT_ID: syntheticInputs.accountId,
    CLOUDFLARE_WORKER_NAME: syntheticInputs.workerName,
    WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
  };
  for (const mode of [FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT]) {
    const check = spawnSync(process.execPath, [bundleRunScript, '--validate'], {
      cwd: root,
      encoding: 'utf8',
      timeout: DRY_RUN_TIMEOUT_MS,
      windowsHide: true,
      env: { ...validateBaseEnv, CLOUDFLARE_DEPLOYMENT_MODE: mode },
    });
    if (check.error || check.status !== 0) {
      throw new Error(`Bundle run.mjs --validate failed for ${mode}: ${check.stderr || check.stdout || check.error?.message}`);
    }
    let event;
    try {
      event = JSON.parse(check.stdout.trim());
    } catch {
      throw new Error(`Bundle run.mjs --validate returned non-JSON output for ${mode}: ${check.stdout.trim()}`);
    }
    if (
      event.event !== 'deployment_inputs_validated' ||
      event.build !== bundleConfig.PREBUILT_BUILD ||
      event.version !== manifest.version ||
      event.mode !== mode
    ) {
      throw new Error(`Bundle run.mjs --validate returned unexpected metadata for ${mode}: ${check.stdout.trim()}`);
    }
  }

  const cases = [
    {
      label: FULL_DEPLOYMENT,
      config: bundleConfig.relayConfig(host, syntheticInputs, FULL_DEPLOYMENT, syntheticState, { prebuilt: true }),
    },
    {
      label: RELAY_ONLY_DEPLOYMENT,
      config: bundleConfig.relayConfig(host, syntheticInputs, RELAY_ONLY_DEPLOYMENT, syntheticState, { prebuilt: true }),
    },
    {
      label: 'console',
      config: bundleConfig.consoleConfig(host, syntheticInputs, syntheticState),
    },
    {
      label: FRONTEND_DEPLOYMENT,
      config: {
        ...bundleConfig.frontendConfig(syntheticInputs),
        vars: { BUNDLED_DIRECTORY_REVISION: 'null' },
      },
    },
  ];

  // Write temporary configs inside bundleHostDir so relative main/assets paths match run.mjs 1:1.
  for (const item of cases) {
    const configPath = join(bundleHostDir, `wrangler.bundle-smoke-${randomUUID()}.json`);
    const args = ['deploy', '--dry-run', '--config', configPath, '--var', `${bundleDeployment.STATE_BINDING}:${JSON.stringify(syntheticState)}`];
    try {
      await writeFile(configPath, JSON.stringify(item.config), { flag: 'wx' });
      const result = spawnSync(process.execPath, [wranglerBin, ...args], {
        cwd: bundleHostDir,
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
    throw new Error('Usage: package.mjs <package|verify|smoke> [--version <vX.Y.Z>] [--commit <sha>] [--out <dir>] [--archive <file>] [--dir <bundle-dir>]');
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
      const { bundleDir, manifest, lockSha256 } = await extractVerifiedBundle({
        archivePath: resolve(flags.archive),
        expectedVersion: flags.version,
        expectedRevision: flags.commit ?? null,
        destinationDir: extractDir,
      });
      await verifyPrebuiltArtifacts(bundleDir);
      console.log(JSON.stringify({ event: 'cloudflare_bundle_verified', bundleDir, lockSha256, ...manifest }));
    } finally {
      await rm(extractDir, { recursive: true, force: true });
    }
  } else {
    if (!flags.dir?.trim()) throw new Error('Missing required --dir bundle directory.');
    const summary = await smokeExtractedBundle(resolve(flags.dir));
    console.log(JSON.stringify({ event: 'cloudflare_bundle_smoked', ...summary }));
  }
}
