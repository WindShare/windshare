import { randomUUID } from 'node:crypto';
import { readWorkerIdentity, STATE_BINDING } from './deployment.mjs';
import { prepareRoute, readFrontendRoute, sameRoute, verifyRoute } from './routing.mjs';
import { confirmConverged, PropagationPendingError } from './verification.mjs';

const FORMAT = 'windshare-cloudflare-frontend-v1';
const DIRECTORY_BINDING = 'DIRECTORY';
export function readFrontendInputs(env) {
  const directory = env.DIRECTORY_KV_ID?.trim() || undefined;
  if (directory !== undefined && !/^[0-9a-f]{32}$/.test(directory)) throw new Error('Invalid directory KV namespace.');
  return { ...readWorkerIdentity(env), route: readFrontendRoute(env), ...(directory ? { directory } : {}) };
}
function retainedState(settings, inputs, endpoint, allowSaaSAttachment = false, previousState = null) {
  if (settings == null) {
    throw new PropagationPendingError(
      'Existing Worker is not this frontend deployment; restore its route or choose a separate Worker name.',
      'worker_settings_absent',
    );
  }
  if (settings.bindings?.some(binding => binding.type === 'durable_object_namespace')) {
    throw new Error('Frontend deployment cannot replace a relay or another stateful Worker. Choose a separate Worker name.');
  }
  const markers = settings.bindings?.filter(binding => binding.name === STATE_BINDING && binding.type === 'plain_text') ?? [];
  if (markers.length === 0) {
    throw new PropagationPendingError(
      'Existing Worker is not this frontend deployment; restore its route or choose a separate Worker name.',
      `missing_binding:${STATE_BINDING}`,
    );
  }
  let state;
  if (markers.length === 1) { try { state = JSON.parse(markers[0].text); } catch { /* Invalid ownership records cannot authorize replacement. */ } }
  if (previousState && state && JSON.stringify(state) === JSON.stringify(previousState) &&
      (JSON.stringify(previousState.route) !== JSON.stringify(inputs.route) || previousState.directory !== inputs.directory)) {
    throw new PropagationPendingError('Frontend ownership changed during upload.', 'stale_frontend_state');
  }
  // The owned frontend can go live before SaaS billing and certificate validation.
  // Later attachment must preserve its primary domain and cannot remove or rebind a link host.
  const attachesSaaS = allowSaaSAttachment && !state?.route?.saasHostname && inputs.route.saasHostname &&
    sameRoute(state?.route, { ...inputs.route, saasHostname: undefined });
  if (state?.format !== FORMAT || !state.deploymentId || state.accountId !== inputs.accountId ||
      state.workerName !== inputs.workerName || state.endpoint !== endpoint || (!sameRoute(state.route, inputs.route) && !attachesSaaS)) {
    throw new Error('Existing Worker is not this frontend deployment; restore its route or choose a separate Worker name.');
  }
  return state;
}
function verifyDirectoryBinding(settings, directory) {
  const matches = settings?.bindings?.filter(binding => binding.name === DIRECTORY_BINDING) ?? [];
  if (!directory) {
    if (matches.length > 0) {
      throw new PropagationPendingError('Directory KV binding is still present after removal.', 'directory_binding_pending');
    }
    return;
  }
  if (matches.length === 0) {
    throw new PropagationPendingError('Directory KV binding is not active yet.', `missing_binding:${DIRECTORY_BINDING}`);
  }
  if (matches.length !== 1 || matches[0].type !== 'kv_namespace' || matches[0].namespace_id !== directory) {
    throw new PropagationPendingError('Directory KV binding does not match configured namespace.', 'directory_binding_pending');
  }
}
export async function verifyFrontend({ cloudflare, inputs, endpoint, previousState, state, verification = { delays: [] } }) {
  await confirmConverged(async () => {
    const latest = await cloudflare.settings();
    const confirmed = retainedState(latest, inputs, endpoint, false, previousState);
    if (state && JSON.stringify(confirmed) !== JSON.stringify(state)) throw new Error('Frontend ownership changed during upload.');
    verifyDirectoryBinding(latest, inputs.directory);
  }, verification);
  await confirmConverged(() => verifyRoute(inputs, cloudflare), verification);
  if (inputs.route.saasHostname) await confirmConverged(() => verifySaaS(inputs, cloudflare, true), verification);
}
export async function deployFrontend({
  inputs, cloudflare, deploy, log = () => {}, newId = randomUUID, wait, verificationDelaysMs,
}) {
  const endpoint = await prepareRoute(inputs, cloudflare);
  if (inputs.route.saasHostname) await verifySaaS(inputs, cloudflare, false);
  const settings = await cloudflare.settings();
  const previousState = settings === null ? null : retainedState(settings, inputs, endpoint, true);
  // Keep create and update state shapes identical so directory KV transitions converge cleanly.
  const state = {
    format: FORMAT,
    deploymentId: previousState === null ? newId() : previousState.deploymentId,
    ...inputs,
    endpoint,
  };
  const kind = previousState === null ? 'create' : 'update';
  log('frontend_prepared', { kind, deploymentId: state.deploymentId, endpoint });
  await deploy({ kind, state });
  const verification = { deploymentId: state.deploymentId, log, wait, delays: verificationDelaysMs };
  await verifyFrontend({ cloudflare, inputs, endpoint, previousState, state, verification });
  log('frontend_verified', { deploymentId: state.deploymentId, endpoint });
  return { kind, state };
}
async function verifySaaS(inputs, cloudflare, deployed) {
  const { zoneId, saasHostname } = inputs.route;
  const hostnames = await cloudflare.customHostnames(zoneId, saasHostname);
  if (!Array.isArray(hostnames) || hostnames.length !== 1 || hostnames[0].hostname !== saasHostname ||
      hostnames[0].status !== 'active' || hostnames[0].ssl?.status !== 'active') {
    throw new Error('Complete Cloudflare for SaaS hostname and certificate validation before deploying the link host.');
  }
  const routes = (await cloudflare.workerRoutes(zoneId)).filter(route => route.pattern === `${saasHostname}/*`);
  if (routes.some(route => route.script !== inputs.workerName)) {
    throw new Error('The SaaS hostname route must belong to this frontend Worker.');
  }
  if (deployed && routes.length !== 1) {
    throw new PropagationPendingError('The SaaS hostname route must belong to this frontend Worker.', 'saas_route_pending');
  }
}
