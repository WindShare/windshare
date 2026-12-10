import { provisionTURN } from './turn.mjs';
import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { appendFile, mkdir, mkdtemp, readFile, rm, rmdir, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import { directoryRevision } from './worker/directory-revision.mjs';
import { cloudflareClient } from './cloudflare.mjs';
import {
  consoleConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  relayConfig,
  resolveDeploymentMetadata,
} from './configuration.mjs';
import { deployFrontend } from './frontend.mjs';
import { deployRelay, readValidatedHostConfig, SECRET_BINDING, STATE_BINDING } from './deployment.mjs';
import {
  DEPLOYMENT_SOURCES,
  MAIN_SOURCE,
  RELEASE_SOURCE,
  validateDeploymentInputs,
} from './preflight.mjs';
import { deploymentReport, deploymentReporter, frontendDeploymentSummary } from './reporting.mjs';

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
  // Load release bundle tooling only for prebuilt bundle deploys so automatic
  // main-source runs stay decoupled from release packaging and fetch scripts.
  const { bundlePaths, readBundleManifest, verifyPrebuiltArtifacts } = await import('./release/bundle.mjs');
  const bundleDir = resolve(rawBundleDir);
  const manifest = await readBundleManifest(bundleDir);
  if (!manifest) {
    throw new Error(`WINDSHARE_CLOUDFLARE_BUNDLE directory is missing manifest.json: ${bundleDir}`);
  }
  await verifyPrebuiltArtifacts(bundleDir, mode);
  return { manifest, paths: bundlePaths(bundleDir) };
}

async function writeGithubOutputs(values) {
  const outputPath = process.env.GITHUB_OUTPUT;
  if (!outputPath) return;
  const lines = Object.entries(values).map(([key, value]) => {
    const text = String(value);
    if (/[\r\n]/.test(text)) throw new Error(`Invalid multiline GitHub output value for ${key}.`);
    return `${key}=${text}\n`;
  }).join('');
  await appendFile(outputPath, lines, 'utf8');
}

function parseRunFlags(argv) {
  const { values } = parseArgs({
    args: argv,
    options: {
      validate: { type: 'boolean', default: false },
      source: { type: 'string' },
    },
    strict: true,
    allowPositionals: false,
  });
  if (values.source !== undefined && !values.validate) {
    throw new Error('--source is only supported with --validate.');
  }
  if (values.source !== undefined && !DEPLOYMENT_SOURCES.has(values.source)) {
    throw new Error(`Invalid --source ${JSON.stringify(values.source)} (expected ${RELEASE_SOURCE} or ${MAIN_SOURCE}).`);
  }
  return {
    validate: values.validate,
    source: values.source ?? null,
  };
}

let failureEvent = 'deployment_failed';

async function main() {
  const argv = process.argv.slice(2);
  if (argv.includes('--validate')) failureEvent = 'deployment_inputs_invalid';
  const { validate, source } = parseRunFlags(argv);
  const { mode, inputs, turnEnabled, requestedVersion } = validateDeploymentInputs(process.env, {
    source,
    version: process.env.INPUT_VERSION ?? '',
  });
  const reporter = deploymentReporter({ githubActions, operationId, mode });
  reporter.protect(inputs);
  const bundle = await loadPrebuiltBundle(mode);
  const prebuilt = Boolean(bundle);
  const { build, version, revision, webArtifact } = resolveDeploymentMetadata({
    mode,
    manifest: bundle?.manifest ?? null,
    env: process.env,
  });
  if (validate) {
    await writeGithubOutputs({ mode });
    const loggedVersion = version ?? requestedVersion;
    reporter.log('deployment_inputs_validated', {
      ...(source ? { source } : { build }),
      ...(loggedVersion ? { version: loggedVersion } : {}),
    });
    return;
  }

  if (mode === FRONTEND_DEPLOYMENT) {
    reporter.log('deployment_started', { workerName: inputs.workerName, build, revision, ...(version ? { version } : {}) });
    if (!webArtifact && !prebuilt) {
      command('pnpm build', [], {
        cwd: join(repositoryRoot, 'web'),
        shell: true,
        env: { WIND_BUILD_REVISION: revision ?? undefined },
      });
    }
    const assets = prebuilt
      ? bundle.paths.webDistDir
      : webArtifact
        ? resolve(webArtifact)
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
      await appendFile(process.env.GITHUB_STEP_SUMMARY, frontendDeploymentSummary({ mode, version, build }), 'utf8');
    }
    return;
  }

  const host = readValidatedHostConfig({
    configPath: prebuilt ? bundle.paths.wranglerConfig : join(hostDirectory, 'wrangler.toml'),
    hostDirectory,
    prebuilt,
  });
  const log = reporter.log;
  const client = workerName => cloudflareClient({ accountId: inputs.accountId, workerName, apiToken: process.env.CLOUDFLARE_API_TOKEN });
  log('deployment_started', { workerName: inputs.workerName, build, revision, ...(version ? { version } : {}) });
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
        relayConfig(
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
    build,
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
    event: failureEvent, operationId, message: error.message,
    ...(error.reason ? { reason: error.reason } : {}),
  }));
  process.exitCode = 1;
});
