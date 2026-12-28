import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { access, appendFile, mkdir, mkdtemp, readFile, rm, rmdir, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import { directoryRevision } from './worker/directory-revision.mjs';
import { cloudflareClient } from './cloudflare.mjs';
import {
  BUNDLE_MANIFEST_FILE,
  consoleConfig,
  frontendConfig,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  relayConfig,
  resolveDeploymentMetadata,
} from './configuration.mjs';
import { deployFrontend } from './frontend.mjs';
import { readValidatedHostConfig, SECRET_BINDING, STATE_BINDING } from './deployment.mjs';
import { validateDeploymentInputs } from './preflight.mjs';
import { applyRelayPlan, deploymentExecution, planAutomaticDeployment, releaseMessage } from './publication.mjs';
import {
  deploymentReport,
  deploymentReporter,
  frontendDeploymentSummary,
  writeGithubOutputs,
} from './reporting.mjs';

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

async function publish(plan, config, { message, ownerPassword }) {
  const configPath = join(hostDirectory, 'wrangler.actions-' + randomUUID() + '.json');
  const args = ['deploy', '--config', configPath, '--keep-vars', '--var', STATE_BINDING + ':' + JSON.stringify(plan.state)];
  if (message) args.push('--message', message);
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
  const manifestPath = join(repositoryRoot, BUNDLE_MANIFEST_FILE);
  try {
    await access(manifestPath);
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
  // Load release bundle verification only inside an extracted bundle so
  // main-source runs stay decoupled from scripts/deploy/cloudflare/release/.
  const { readBundleManifest, verifyPrebuiltArtifacts } = await import('./release/bundle.mjs');
  const manifest = await readBundleManifest(repositoryRoot);
  if (!manifest) return null;
  await verifyPrebuiltArtifacts(repositoryRoot, mode);
  return manifest;
}

function parseRunPhase(argv) {
  const { values } = parseArgs({
    args: argv,
    options: {
      validate: { type: 'boolean' },
      'api-only': { type: 'boolean' },
    },
    strict: true,
    allowPositionals: false,
  });
  if (values.validate && values['api-only']) throw new Error('Choose either --validate or --api-only.');
  if (values.validate) return 'validate';
  return values['api-only'] ? 'api-only' : 'apply';
}

const argv = process.argv.slice(2);
let failureEvent = argv.includes('--validate') ? 'deployment_inputs_invalid' : 'deployment_failed';

async function main() {
  const phase = parseRunPhase(argv);
  const validate = phase === 'validate';
  const deployment = validateDeploymentInputs(process.env);
  const { mode, inputs, turnEnabled } = deployment;
  const reporter = deploymentReporter({ githubActions, operationId, mode });
  reporter.protect(inputs);
  const manifest = await loadPrebuiltBundle(mode);
  const prebuilt = Boolean(manifest);
  const { build, version, revision, webArtifact } = resolveDeploymentMetadata({
    mode,
    manifest,
    env: process.env,
  });
  const apiToken = process.env.CLOUDFLARE_API_TOKEN;
  const client = workerName => cloudflareClient({ accountId: inputs.accountId, workerName, apiToken });
  const bundleSha256 = process.env.WINDSHARE_BUNDLE_SHA256;
  const automatic = process.env.GITHUB_EVENT_NAME === 'push';
  if (phase === 'api-only' && !(automatic && prebuilt && process.env.GITHUB_OUTPUT)) {
    throw new Error('--api-only requires an automatic release bundle run with GITHUB_OUTPUT.');
  }
  const message = prebuilt && (automatic || bundleSha256)
    ? releaseMessage({ ...deployment, version, bundleSha256, apiToken }) : undefined;
  const log = reporter.log;
  // Source and manual validation are offline. Only automatic release bundles
  // can schedule a separate API-only apply before installing tools.
  if (validate && !(automatic && prebuilt)) {
    await writeGithubOutputs({ mode });
    log('deployment_inputs_validated', { build, ...(version ? { version } : {}) });
    return;
  }

  let decision = { kind: 'publish' };
  if (automatic) {
    failureEvent = 'deployment_check_failed';
    decision = await planAutomaticDeployment({ ...deployment, message, client });
    const { kind, reason, state } = decision;
    log('deployment_planned', { kind, reason, deploymentId: state?.deploymentId, build, version, revision });
  }
  const execution = deploymentExecution(decision);
  if (phase !== 'apply') await writeGithubOutputs({ mode, operation: decision.kind, execution });
  if (execution === 'none') {
    const target = decision.reason === 'console_split_traffic' ? 'companion console' : 'Worker';
    const summary = decision.kind === 'deferred'
      ? `Automatic deployment skipped because the ${target} is splitting traffic across versions. ` +
        'Finish the rollout before the next push, or deploy manually to replace it.\n'
      : `WindShare ${version} (${mode}) is already deployed. No changes.\n`;
    if (process.env.GITHUB_STEP_SUMMARY) await appendFile(process.env.GITHUB_STEP_SUMMARY, summary);
    return;
  }
  if (validate) return;
  if (phase === 'api-only' && execution === 'wrangler') {
    // Keep npm ci outside the step holding deployment secrets. The regular
    // apply will recheck ownership and traffic after installation.
    log('deployment_requires_wrangler', { kind: decision.kind, reason: decision.reason });
    return;
  }
  failureEvent = 'deployment_failed';

  if (mode === FRONTEND_DEPLOYMENT) {
    reporter.log('deployment_started', { workerName: inputs.workerName, build, revision, ...(version ? { version } : {}) });
    if (!webArtifact && !prebuilt) {
      command('pnpm build', [], {
        cwd: join(repositoryRoot, 'web'),
        shell: true,
        env: { WIND_BUILD_REVISION: revision ?? undefined },
      });
    }
    const assets = webArtifact ? resolve(webArtifact) : join(repositoryRoot, 'web/dist');
    let bundledDirectory = null;
    try {
      bundledDirectory = await directoryRevision(await readFile(join(assets, '.well-known/windshare-network'), 'utf8'));
    } catch (error) { if (error.code !== 'ENOENT') throw error; }
    const config = frontendConfig(inputs, assets);
    config.vars = { BUNDLED_DIRECTORY_REVISION: JSON.stringify(bundledDirectory) };
    await deployFrontend({
      inputs,
      cloudflare: client(inputs.workerName),
      log: reporter.log,
      deploy: plan => publish(plan, config, { message }),
    });
    if (githubActions && process.env.GITHUB_STEP_SUMMARY) {
      await appendFile(process.env.GITHUB_STEP_SUMMARY, frontendDeploymentSummary({ mode, version, build }), 'utf8');
    }
    return;
  }

  const host = execution === 'wrangler' ? readValidatedHostConfig(hostDirectory) : null;
  log('deployment_started', { kind: decision.kind, build, revision, version, endpoint: decision.state?.endpoint,
    consoleEndpoint: decision.state?.consoleEndpoint });
  const { result, warning } = await applyRelayPlan(decision, {
    inputs, turnEnabled, cloudflare: client(inputs.workerName), consoleCloudflare: client(inputs.workerName + '-console'), log,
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
        relayConfig(host, inputs, mode, plan.state, { prebuilt }),
        { message, ownerPassword: inputs.ownerPassword },
      );
    },
    deployConsole: plan => publish(plan, consoleConfig(host, inputs, plan.state), { message }),
  });
  if (warning && process.env.GITHUB_STEP_SUMMARY) await appendFile(process.env.GITHUB_STEP_SUMMARY, warning + '\n\n');
  if (!result) {
    if (process.env.GITHUB_STEP_SUMMARY) {
      const action = decision.kind === 'repair-console' ? 'Console repaired.' : 'Checked managed TURN.';
      await appendFile(process.env.GITHUB_STEP_SUMMARY, `WindShare ${version} (${mode}) is already deployed. ${action}\n`);
    }
    return;
  }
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
