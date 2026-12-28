import { createHmac } from 'node:crypto';
import { FRONTEND_DEPLOYMENT } from './configuration.mjs';
import { deployRelay, ownsCompanion, publishCompanion, readDeployment, verifyCompanionRoute } from './deployment.mjs';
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

export async function planRelease({ message, mode, inputs, turnEnabled, client }) {
  const worker = client(inputs.workerName);
  const settings = await worker.settings();
  if (!settings) return { kind: 'publish', reason: 'worker_missing' };
  const messageOnWorker = await worker.activeVersionMessage(mode === FRONTEND_DEPLOYMENT ? undefined : changedTURNBinding);
  if (messageOnWorker !== message) return { kind: 'publish', reason: 'release_changed' };

  const endpoint = await prepareRoute(inputs, worker);
  if (mode === FRONTEND_DEPLOYMENT) {
    const reason = await routeDrift(() => verifyFrontend({ cloudflare: worker, inputs, endpoint }));
    return reason ? { kind: 'publish', reason } : { kind: 'unchanged' };
  }

  // Ownership errors must stop the run before any companion or secret can be changed.
  const { state } = readDeployment(settings, inputs, endpoint);
  const drift = await routeDrift(() => verifyRoute(inputs, worker));
  if (drift) return { kind: 'publish', reason: drift };
  if (inputs.route.kind === 'workers-dev') {
    const companion = client(inputs.workerName + '-console');
    if (!await ownsCompanion(companion, state)) return { kind: 'repair-console', reason: 'console_missing', state };
    const reason = await routeDrift(() => verifyCompanionRoute(companion));
    if (reason || await companion.activeVersionMessage() !== message) {
      return { kind: 'repair-console', reason: reason ?? 'console_changed', state };
    }
  }
  const reason = await turnRepairReason(worker, settings, state, turnEnabled);
  return reason ? { kind: 'reconcile-turn', reason, state } : { kind: 'unchanged' };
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
