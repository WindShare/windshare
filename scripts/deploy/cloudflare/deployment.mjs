import { randomUUID } from 'node:crypto';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { prepareRoute, readRoute, sameRoute, verifyRoute } from './routing.mjs';
import { confirmConverged, PropagationPendingError } from './verification.mjs';

export const STATE_BINDING = 'WINDSHARE_DEPLOYMENT';
export const SECRET_BINDING = 'OWNER_PASSWORD';
export const SHARE_BINDING = 'SHARES';
export const SHARE_CLASS = 'ShareRelayObject';
export const ACCESS_BINDING = 'ACCESS';
export const ACCESS_CLASS = 'AccessObject';
export const PAIRING_BINDING = 'PAIRING';
export const PAIRING_CLASS = 'PairingObject';
const OBJECTS = [
  [SHARE_BINDING, SHARE_CLASS], [ACCESS_BINDING, ACCESS_CLASS], [PAIRING_BINDING, PAIRING_CLASS],
];
export const RELAY_BINDING = 'RELAY';
const STATE_FORMAT = 'windshare-cloudflare-deployment-v3';
// Namespace identity survives a code update. Only a fresh deployment can attest
// to incompatible changes in the share records or Access registration index.
const STORAGE_FORMAT = 'share-record-v8/access-epoch-v1';
const MAX_STATE_BYTES = 5 * 1024;
const WORKER_NAME = /^[a-z0-9](?:[a-z0-9-]{0,53}[a-z0-9])?$/;
const ACCOUNT_ID = /^[a-f0-9]{32}$/;

export function readInputs(env) {
  const inputs = {
    ...readWorkerIdentity(env),
    ownerPassword: env.WINDSHARE_OWNER_PASSWORD, route: readRoute(env),
  };
  requireValue(typeof inputs.ownerPassword === 'string' && inputs.ownerPassword.length >= 16,
    'Set WINDSHARE_OWNER_PASSWORD in GitHub Secrets to a password of at least 16 characters.');
  return inputs;
}
export function readWorkerIdentity(env) {
  const inputs = { accountId: env.CLOUDFLARE_ACCOUNT_ID, workerName: env.CLOUDFLARE_WORKER_NAME };
  requireValue(ACCOUNT_ID.test(inputs.accountId ?? ''), 'Set CLOUDFLARE_ACCOUNT_ID to your 32-character account ID.');
  requireValue(WORKER_NAME.test(inputs.workerName ?? ''), 'Set CLOUDFLARE_WORKER_NAME to a DNS label of at most 55 characters.');
  return inputs;
}
function requireValue(condition, message) { if (!condition) throw new Error(message); }
function binding(settings, name, type) {
  if (settings == null) {
    throw new PropagationPendingError(
      `Existing Worker is missing its ${name} ${type} binding.`,
      'worker_settings_absent',
    );
  }
  const matches = settings.bindings?.filter(item => item.name === name) ?? [];
  if (matches.length === 0) {
    throw new PropagationPendingError(
      `Existing Worker is missing its ${name} ${type} binding.`,
      `missing_binding:${name}`,
    );
  }
  requireValue(matches.length === 1 && matches[0].type === type, `Existing Worker is missing its ${name} ${type} binding.`);
  return matches[0];
}
export function createDeploymentState({ accountId, workerName, route }, deploymentId, endpoint, consoleEndpoint) {
  return { format: STATE_FORMAT, storageFormat: STORAGE_FORMAT, deploymentId, accountId,
    workerName, route, endpoint, consoleEndpoint };
}
function stateFrom(settings) {
  const text = binding(settings, STATE_BINDING, 'plain_text').text;
  requireValue(typeof text === 'string' && Buffer.byteLength(text) <= MAX_STATE_BYTES, 'Invalid deployment record.');
  let state;
  try { state = JSON.parse(text); } catch { throw new Error('Invalid deployment record.'); }
  if (state?.format === 'windshare-cloudflare-deployment-v2' ||
      (state?.format === STATE_FORMAT && state.storageFormat !== STORAGE_FORMAT)) {
    throw Object.assign(new Error(
      'Incompatible relay storage. Deploy a new Worker with fresh SHARES and ACCESS namespaces and enroll devices again. ' +
      'See docs/deploy/cloudflare-relay.md before reusing a Worker or companion console name.',
    ), { reason: 'incompatible_relay_storage' });
  }
  requireValue(state?.format === STATE_FORMAT && typeof state.deploymentId === 'string' && state.deploymentId.length > 0,
    'Unsupported deployment record; refusing to replace the existing Worker.');
  return state;
}
function consoleAddress(inputs, endpoint) {
  return inputs.route.kind === 'custom-domain'
    ? `https://${inputs.route.consoleHostname}`
    : endpoint.replace(`https://${inputs.workerName}.`, `https://${inputs.workerName}-console.`);
}
export function readDeployment(settings, inputs, endpoint) {
  const state = stateFrom(settings);
  requireValue(state.accountId === inputs.accountId && state.workerName === inputs.workerName &&
    state.endpoint === endpoint && sameRoute(state.route, inputs.route),
  'Deployment address changed; restore the original account, Worker name and route configuration.');
  requireValue(state.consoleEndpoint === consoleAddress(inputs, endpoint), 'Console address changed; restore its original route.');
  binding(settings, SECRET_BINDING, 'secret_text');
  const namespace = (name, className) => {
    const item = binding(settings, name, 'durable_object_namespace');
    requireValue(item.class_name === className && /^[a-f0-9]{32}$/.test(item.namespace_id ?? '') &&
      (!item.script_name || item.script_name === inputs.workerName) && !item.environment,
    `Existing ${name} storage does not belong to this Worker.`);
    return item.namespace_id;
  };
  // A v2-access installation has no pairing namespace until its first
  // additive migration. An existing binding must already belong to this Worker.
  const pairingNamespaceId = settings.bindings.some(item => item.name === PAIRING_BINDING)
    ? namespace(PAIRING_BINDING, PAIRING_CLASS) : null;
  const namespaceId = namespace(SHARE_BINDING, SHARE_CLASS);
  const accessNamespaceId = namespace(ACCESS_BINDING, ACCESS_CLASS);
  const ids = [namespaceId, accessNamespaceId, pairingNamespaceId].filter(Boolean);
  requireValue(new Set(ids).size === ids.length, 'Worker storage namespaces must be distinct.');
  return { state, namespaceId, accessNamespaceId, pairingNamespaceId };
}
export function validateHostConfig(config) {
  requireValue(config.workers_dev === true && config.preview_urls === false && !config.route && !(config.routes?.length),
    'Source routing must remain generic; repository Secrets select the deployment route.');
  for (const [name, className] of OBJECTS) {
    const items = config.durable_objects?.bindings?.filter(item => item.name === name) ?? [];
    requireValue(items.length === 1 && items[0].class_name === className && !items[0].script_name && !items[0].environment,
      `Source configuration must retain the local ${name} / ${className} binding.`);
    let creations = 0;
    for (const migration of config.migrations ?? []) {
      if (migration.new_sqlite_classes?.includes(className)) creations++;
      requireValue(!migration.deleted_classes?.includes(className) && !migration.new_classes?.includes(className) &&
        !migration.renamed_classes?.some(item => item.from === className || item.to === className) &&
        !migration.transferred_classes?.some(item => item.from === className || item.to === className),
      'Automatic updates cannot delete, rename or transfer storage.');
    }
    requireValue(creations === 1, `Keep the original SQLite ${className} creation migration.`);
  }
  for (const name of [STATE_BINDING, SECRET_BINDING]) {
    requireValue(!Object.hasOwn(config.vars ?? {}, name), `Source configuration cannot supply ${name}.`);
  }
}
export function readValidatedHostConfig(hostDirectory) {
  // Load Wrangler lazily so pre-`npm ci` preflight and archive checks remain zero-dependency.
  const require = createRequire(join(hostDirectory, 'package.json'));
  const { experimental_readRawConfig, unstable_readConfig } = require('wrangler');
  const source = { config: join(hostDirectory, 'wrangler.toml') };
  validateHostConfig(unstable_readConfig(source));
  return experimental_readRawConfig(source).rawConfig;
}
export function verifyConsole(settings, state) {
  // An occupied name without a complete ownership record must never authorize a repair.
  requireValue(state != null, 'Companion console name is already in use.');
  requireValue(JSON.stringify(stateFrom(settings)) === JSON.stringify(state), 'Companion console belongs to another deployment.');
  const relay = binding(settings, RELAY_BINDING, 'service');
  requireValue(
    relay.service === state.workerName && (!relay.environment || relay.environment === 'production') && !relay.entrypoint,
    'Companion console must bind the authoritative relay Worker.',
  );
}
export async function verifyCompanionRoute(consoleCloudflare) {
  const route = await consoleCloudflare.route();
  if (route.enabled !== true || route.previews_enabled !== false) {
    throw new PropagationPendingError('Companion console route did not match.', 'console_route_pending');
  }
}
export async function publishCompanion({ consoleCloudflare, deployConsole }, plan, verification) {
  await deployConsole(plan);
  await confirmConverged(async () => {
    verifyConsole(await consoleCloudflare.settings(), plan.state);
    await verifyCompanionRoute(consoleCloudflare);
  }, verification);
}
export async function deployRelay({
  inputs, cloudflare, consoleCloudflare, deploy, deployConsole,
  log = () => {}, newId = randomUUID, wait, verificationDelaysMs,
}) {
  const endpoint = await prepareRoute(inputs, cloudflare);
  const consoleEndpoint = consoleAddress(inputs, endpoint);
  const existing = await cloudflare.settings();
  const retained = existing === null ? null : readDeployment(existing, inputs, endpoint);
  const state = retained?.state ?? createDeploymentState(inputs, newId(), endpoint, consoleEndpoint);
  const plan = retained ? { kind: 'update', ...retained } : { kind: 'create', state };
  if (inputs.route.kind === 'workers-dev') {
    requireValue(consoleCloudflare && deployConsole, 'A workers.dev deployment requires its companion console.');
    const consoleSettings = await consoleCloudflare.settings();
    if (consoleSettings !== null) verifyConsole(consoleSettings, retained?.state);
  }
  log('deployment_prepared', { kind: plan.kind, deploymentId: state.deploymentId, endpoint, consoleEndpoint });
  await deploy(plan);
  const verification = { deploymentId: state.deploymentId, log, wait, delays: verificationDelaysMs };
  const confirmed = await confirmConverged(async () => {
    const current = readDeployment(await cloudflare.settings(), inputs, endpoint);
    if (!current.pairingNamespaceId) {
      throw new PropagationPendingError('Missing PAIRING after deployment.', 'missing_binding:PAIRING');
    }
    requireValue(JSON.stringify(current.state) === JSON.stringify(state), 'Deployment record changed during upload.');
    if (retained) {
      requireValue(
        current.namespaceId === retained.namespaceId && current.accessNamespaceId === retained.accessNamespaceId &&
          (!retained.pairingNamespaceId || current.pairingNamespaceId === retained.pairingNamespaceId),
        'Storage namespace changed during deployment.',
      );
    }
    return current;
  }, verification);
  await confirmConverged(() => verifyRoute(inputs, cloudflare), verification);
  if (inputs.route.kind === 'workers-dev') {
    await publishCompanion({ consoleCloudflare, deployConsole }, plan, verification);
  }
  log('deployment_verified', { deploymentId: state.deploymentId, endpoint, consoleEndpoint,
    namespaceId: confirmed.namespaceId, accessNamespaceId: confirmed.accessNamespaceId,
    pairingNamespaceId: confirmed.pairingNamespaceId });
  return { ...confirmed, kind: plan.kind };
}
