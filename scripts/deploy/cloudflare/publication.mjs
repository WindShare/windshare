import { createHmac } from 'node:crypto';
import { FRONTEND_DEPLOYMENT } from './configuration.mjs';
import { readDeployment, verifyCompanion } from './deployment.mjs';
import { verifyFrontend } from './frontend.mjs';
import { prepareRoute, verifyRoute } from './routing.mjs';
import { hasTURNBinding } from './turn.mjs';
import { PropagationPendingError } from './verification.mjs';

export function releaseMessage({ version, bundleSha256, apiToken, mode, inputs, turnEnabled }) {
  if (!/^[a-f0-9]{64}$/.test(bundleSha256)) throw new Error('Invalid verified bundle digest.');
  // The owner password is write-only. Key the comparison so public version metadata
  // neither exposes the password nor provides an unkeyed password verifier.
  const fingerprint = createHmac('sha256', apiToken)
    .update(JSON.stringify({ bundleSha256, mode, inputs, turnEnabled }))
    .digest('base64url');
  return `WindShare ${version} (${mode}) ${fingerprint}`;
}

export async function releaseIsCurrent({ message, mode, inputs, turnEnabled, client }) {
  const worker = client(inputs.workerName);
  const settings = await worker.settings();
  if (!settings || await worker.activeVersionMessage() !== message) return false;

  // An upload can succeed before routing, the companion Worker or TURN. A retry
  // must finish that deployment even if the primary Worker already serves the bundle.
  try {
    const endpoint = await prepareRoute(inputs, worker);
    if (mode === FRONTEND_DEPLOYMENT) {
      await verifyFrontend({ cloudflare: worker, inputs, endpoint });
      return true;
    }
    const { state } = readDeployment(settings, inputs, endpoint);
    if (turnEnabled !== hasTURNBinding(settings)) return false;
    await verifyRoute(inputs, worker);
    if (inputs.route.kind === 'workers-dev') {
      const consoleWorker = client(inputs.workerName + '-console');
      await verifyCompanion(consoleWorker, state);
      if (await consoleWorker.activeVersionMessage() !== message) return false;
    }
    return true;
  } catch (error) {
    if (error instanceof PropagationPendingError) return false;
    throw error;
  }
}
