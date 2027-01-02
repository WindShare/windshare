import { createHmac } from 'node:crypto';
import { FRONTEND_DEPLOYMENT } from './configuration.mjs';
import { deployRelay, publishCompanion, readDeployment, verifyCompanionRoute, verifyConsole } from './deployment.mjs';
import { verifyFrontend } from './frontend.mjs';
import { prepareRoute, verifyRoute } from './routing.mjs';
import { changedTURNBinding, provisionTURN, turnRepairReason } from './turn.mjs';
import { PropagationPendingError } from './verification.mjs';

export function releaseMessage({ version, bundleSha256, apiToken, mode, inputs }) {
  if (!/^[a-f0-9]{64}$/.test(bundleSha256)) throw new Error('Invalid verified bundle digest.');
  // The owner password is write-only. Key the comparison so public version metadata
  // neither exposes the password nor provides an unkeyed password verifier.
  const fingerprint = createHmac('sha256', apiToken)
    .update(JSON.stringify({ bundleSha256, mode, inputs }))
    .digest('base64url');
  return `WindShare ${version} (${mode}) ${fingerprint}`;
}

async function routeDrift(verify) {
  try {
    await verify();
    return null;
  } catch (error) {
    if (error instanceof PropagationPendingError) return error.reason;
    throw error;
  }
}

async function inspectWorker(worker) {
  const settings = await worker.settings();
  if (settings === null) return { kind: 'missing' };
  return { ...await worker.activeDeployment(), settings };
}

export async function planAutomaticDeployment({ message, mode, inputs, turnEnabled, client }) {
  // A full upload also replaces the workers.dev console. Check both targets
  // before a changed release or a broken route can short-circuit the plan.
  const worker = client(inputs.workerName);
  const active = await inspectWorker(worker);
  if (active.kind === 'split-traffic') return { kind: 'deferred', reason: 'worker_split_traffic' };
  const hasCompanion = mode !== FRONTEND_DEPLOYMENT && inputs.route.kind === 'workers-dev';
  const companion = hasCompanion ? client(inputs.workerName + '-console') : null;
  const consoleActive = companion && await inspectWorker(companion);
  if (consoleActive?.kind === 'split-traffic') return { kind: 'deferred', reason: 'console_split_traffic' };
  if (active.kind === 'missing') return { kind: 'publish', reason: 'worker_missing' };
  if (!message) return { kind: 'publish', reason: 'source_build' };

  const identity = await active.releaseIdentity(mode === FRONTEND_DEPLOYMENT ? undefined : changedTURNBinding);
  if (identity.kind === 'unmarked') return { kind: 'publish', reason: 'release_unmarked' };
  if (identity.message !== message) return { kind: 'publish', reason: 'release_changed' };

  const endpoint = await prepareRoute(inputs, worker);
  if (mode === FRONTEND_DEPLOYMENT) {
    const reason = await routeDrift(() => verifyFrontend({ cloudflare: worker, inputs, endpoint }));
    return reason ? { kind: 'publish', reason } : { kind: 'unchanged' };
  }

  // Ownership errors must stop the run before any companion or secret can be changed.
  const { state, pairingNamespaceId } = readDeployment(active.settings, inputs, endpoint);
  if (!pairingNamespaceId) return { kind: 'publish', reason: 'missing_binding:PAIRING' };
  const drift = await routeDrift(() => verifyRoute(inputs, worker));
  if (drift) return { kind: 'publish', reason: drift };
  if (companion) {
    if (consoleActive.kind === 'missing') return { kind: 'repair-console', reason: 'console_missing', state };
    verifyConsole(consoleActive.settings, state);
    const reason = await routeDrift(() => verifyCompanionRoute(companion));
    if (reason) return { kind: 'repair-console', reason, state };
    const consoleIdentity = await consoleActive.releaseIdentity();
    if (consoleIdentity.kind === 'unmarked') return { kind: 'repair-console', reason: 'console_unmarked', state };
    if (consoleIdentity.message !== message) return { kind: 'repair-console', reason: 'console_changed', state };
  }
  const reason = await turnRepairReason(worker, active.settings, state, turnEnabled);
  return reason ? { kind: 'reconcile-turn', reason, state } : { kind: 'unchanged' };
}

// The bundle owns the mapping so a fork can schedule tools without knowing
// which operations a particular release implements via the Cloudflare API.
export function deploymentExecution({ kind }) {
  switch (kind) {
    case 'unchanged':
    case 'deferred':
      return 'none';
    case 'reconcile-turn':
      return 'api-only';
    case 'repair-console':
    case 'publish':
      return 'wrangler';
    default:
      throw new Error('Unknown deployment operation.');
  }
}

export async function applyRelayPlan(plan, options) {
  const { inputs, cloudflare, turnEnabled, log } = options;
  let result;
  switch (plan.kind) {
    case 'publish':
      result = await deployRelay(options);
      break;
    case 'repair-console':
      await publishCompanion(options, plan, { deploymentId: plan.state.deploymentId, log });
      log('console_repaired', { deploymentId: plan.state.deploymentId });
      break;
    case 'reconcile-turn':
      break;
    case 'deferred':
    case 'unchanged':
      return {};
    default:
      throw new Error('Unknown relay deployment plan.');
  }
  const { deploymentId } = (result ?? plan).state;
  const warning = await provisionTURN({
    client: cloudflare, workerName: inputs.workerName, deploymentId, enabled: turnEnabled, log,
  });
  return { result, warning };
}
