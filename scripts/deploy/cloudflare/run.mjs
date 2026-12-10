import { provisionTURN } from './turn.mjs';
import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { appendFile, mkdir, mkdtemp, readFile, rm, rmdir, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  bundlePaths,
  readBundleManifest,
  readValidatedHostConfig,
  verifyPrebuiltArtifacts,
} from './bundle.mjs';
import { directoryRevision } from './directory-revision.mjs';
import { cloudflareClient } from './cloudflare.mjs';
import {
  consoleConfig,
  deploymentConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  managedTURNEnabled,
  readDeploymentMode,
  SOURCE_MAIN,
  SOURCE_RELEASE,
} from './configuration.mjs';
import { deployFrontend, readFrontendInputs } from './frontend.mjs';
import { deployRelay, readInputs, SECRET_BINDING, STATE_BINDING } from './deployment.mjs';
import { deploymentReport, deploymentReporter } from './reporting.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
const hostDirectory = join(repositoryRoot, 'relay-rust/crates/relay-cloudflare');
const COMMAND_TIMEOUT_MS = 20 * 60 * 1000;
const operationId = process.env.GITHUB_RUN_ID ?? randomUUID();
const githubActions = process.env.GITHUB_ACTIONS === 'true';

function command(program, args, options = {}) {
  const { env, ...commandOptions } = options;
  const result = spawnSync(program, args, {
    cwd: hostDirectory, stdio: 'inherit', timeout: COMMAND_TIMEOUT_MS, windowsHide: true,
    env: { ...process.env, CI: 'true', WRANGLER_SEND_METRICS: 'false', WRANGLER_LOG: githubActions ? 'error' : 'info',
      ...(githubActions ? { WRANGLER_WRITE_LOGS: 'false' } : {}), ...env }, ...commandOptions,
  });
  if (result.error || result.status !== 0) throw new Error(program + ' failed (exit ' + (result.status ?? 'unavailable') + ').');
}

async function publish(plan, config, ownerPassword) {
  const configPath = join(hostDirectory, 'wrangler.actions-' + randomUUID() + '.json');
  const args = ['deploy', '--config', configPath, '--keep-vars', '--var', STATE_BINDING + ':' + JSON.stringify(plan.state)];
  let secretDirectory;
  try {
    await writeFile(configPath, JSON.stringify(config), { flag: 'wx' });
    if (ownerPassword !== undefined) {
      secretDirectory = await mkdtemp(join(tmpdir(), 'windshare-owner-'));
      const secretsFile = join(secretDirectory, 'secrets.json');
      await writeFile(secretsFile, JSON.stringify({ [SECRET_BINDING]: ownerPassword }), { mode: 0o600, flag: 'wx' });
      args.push('--secrets-file', secretsFile);
    }
    command(process.execPath, [join(hostDirectory, 'node_modules/wrangler/bin/wrangler.js'), ...args]);
  } finally {
    await rm(configPath, { force: true });
    if (secretDirectory) {
      await rm(join(secretDirectory, 'secrets.json'), { force: true });
      await rmdir(secretDirectory);
    }
  }
}

async function loadPrebuiltBundle(mode) {
  const rawBundleDir = process.env.WINDSHARE_CLOUDFLARE_BUNDLE?.trim() || '';
  if (!rawBundleDir) return null;
  if (process.env.WINDSHARE_WEB_ARTIFACT?.trim()) {
    throw new Error('Cannot combine WINDSHARE_CLOUDFLARE_BUNDLE and WINDSHARE_WEB_ARTIFACT.');
  }
  const bundleDir = resolve(rawBundleDir);
  const manifest = await readBundleManifest(bundleDir);
  if (!manifest) {
    throw new Error(`WINDSHARE_CLOUDFLARE_BUNDLE directory is missing manifest.json: ${bundleDir}`);
  }
  await verifyPrebuiltArtifacts(bundleDir, mode);
  return { manifest, paths: bundlePaths(bundleDir) };
}

async function main() {
  const validateOnly = process.argv.includes('--validate-only');
  const mode = readDeploymentMode(process.env);
  const bundle = await loadPrebuiltBundle(mode);
  const prebuilt = Boolean(bundle);
  const sourceKind = bundle ? SOURCE_RELEASE : SOURCE_MAIN;
  const version = bundle?.manifest.version ?? null;
  const revision = bundle?.manifest.revision ?? process.env.WIND_BUILD_REVISION ?? process.env.GITHUB_SHA ?? null;

  if (mode === FRONTEND_DEPLOYMENT) {
    const inputs = readFrontendInputs(process.env);
    const directory = process.env.WINDSHARE_WEB_ARTIFACT?.trim() || '';
    if (validateOnly) return;
    const reporter = deploymentReporter({ githubActions, operationId, mode });
    reporter.protect(inputs);
    reporter.log('deployment_started', { workerName: inputs.workerName, source: sourceKind, revision, ...(version ? { version } : {}) });
    if (!directory && !prebuilt) {
      command('pnpm build', [], {
        cwd: join(repositoryRoot, 'web'),
        shell: true,
        env: { WIND_BUILD_REVISION: revision ?? undefined },
      });
    }
    const assets = prebuilt
      ? bundle.paths.webDistDir
      : directory
        ? resolve(directory)
        : join(repositoryRoot, 'web/dist');
    let bundledDirectory = null;
    try {
      bundledDirectory = await directoryRevision(await readFile(join(assets, '.well-known/windshare-network'), 'utf8'));
    } catch (error) { if (error.code !== 'ENOENT') throw error; }
    const config = frontendConfig(inputs, assets, prebuilt ? { main: bundle.paths.frontendEntry } : {});
    config.vars = { BUNDLED_DIRECTORY_REVISION: JSON.stringify(bundledDirectory) };
    await deployFrontend({
      inputs,
      cloudflare: cloudflareClient({ ...inputs, apiToken: process.env.CLOUDFLARE_API_TOKEN }),
      log: reporter.log,
      deploy: plan => publish(plan, config),
    });
    if (githubActions && process.env.GITHUB_STEP_SUMMARY) {
      const lines = ['### Frontend deployed', '', `Mode: ${mode}`, ''];
      if (version) lines.push(`Version: ${version}`, '');
      else lines.push(`Source: ${sourceKind}`, '');
      await appendFile(process.env.GITHUB_STEP_SUMMARY, lines.join('\n'), 'utf8');
    }
    return;
  }

  const inputs = readInputs(process.env);
  const turnEnabled = managedTURNEnabled(process.env);
  if (validateOnly) return;

  const reporter = deploymentReporter({ githubActions, operationId, mode });
  reporter.protect(inputs);
  const host = readValidatedHostConfig({
    configPath: prebuilt ? bundle.paths.wranglerConfig : join(hostDirectory, 'wrangler.toml'),
    hostDirectory,
    prebuilt,
  });
  const log = reporter.log;
  const client = workerName => cloudflareClient({ accountId: inputs.accountId, workerName, apiToken: process.env.CLOUDFLARE_API_TOKEN });
  log('deployment_started', { workerName: inputs.workerName, source: sourceKind, revision, ...(version ? { version } : {}) });
  const result = await deployRelay({
    inputs, cloudflare: client(inputs.workerName), consoleCloudflare: client(inputs.workerName + '-console'), log,
    deploy: async plan => {
      if (mode === FULL_DEPLOYMENT && !prebuilt) {
        command('pnpm build', [], {
          cwd: join(repositoryRoot, 'web'),
          shell: true,
          env: { WIND_BUILD_REVISION: revision ?? undefined },
        });
      }
      await publish(
        plan,
        deploymentConfig(
          host,
          inputs,
          mode,
          plan.state,
          prebuilt
            ? { prebuilt: true, main: bundle.paths.relayEntry, assetsDirectory: bundle.paths.webDistDir }
            : {},
        ),
        inputs.ownerPassword,
      );
    },
    deployConsole: plan => publish(
      plan,
      consoleConfig(host, inputs, plan.state, prebuilt ? { main: bundle.paths.consoleEntry } : {}),
    ),
  });
  const warning = await provisionTURN({ client: client(inputs.workerName), workerName: inputs.workerName, deploymentId: result.state.deploymentId, enabled: turnEnabled, log });
  if (warning && process.env.GITHUB_STEP_SUMMARY) await appendFile(process.env.GITHUB_STEP_SUMMARY, warning + '\n\n');
  const destination = process.env.WINDSHARE_DEPLOYMENT_OUTPUT || (githubActions ? undefined : join(tmpdir(), 'windshare-deployment'));
  const { file, summary } = deploymentReport(result, {
    githubActions,
    mode,
    revision,
    version,
    source: sourceKind,
    outputDirectory: destination ? resolve(destination) : undefined,
  });
  if (file) {
    await mkdir(file.directory, { recursive: true });
    await writeFile(join(file.directory, 'deployment.json'), JSON.stringify(file.data, null, 2) + '\n', { mode: 0o600 });
  }
  if (process.env.GITHUB_STEP_SUMMARY) await appendFile(process.env.GITHUB_STEP_SUMMARY, summary);
  console.log(summary);
  log('onboarding_ready', { deploymentId: result.state.deploymentId });
}

main().catch(error => {
  console.error(JSON.stringify({
    event: 'deployment_failed', operationId, message: error.message,
    ...(error.reason ? { reason: error.reason } : {}),
  }));
  process.exitCode = 1;
});
