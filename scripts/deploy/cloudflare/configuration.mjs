import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';

export const FULL_DEPLOYMENT = 'full';
export const RELAY_ONLY_DEPLOYMENT = 'relay-only';
export const FRONTEND_DEPLOYMENT = 'frontend';
export const PREBUILT_BUILD = 'prebuilt';
export const ARTIFACT_BUILD = 'artifact';
export const SOURCE_BUILD = 'source';
export const RELEASE_VERSION_PATTERN = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;
const RELAY_ENTRY = 'entry.mjs';
const CONSOLE_ENTRY = 'console-entry.mjs';
const FRONTEND_ENTRY = '../../../scripts/deploy/cloudflare/frontend-entry.mjs';
const FRONTEND_DIRECTORY = '../../../web/dist';
function validateMode(mode) {
  if (![FULL_DEPLOYMENT, RELAY_ONLY_DEPLOYMENT, FRONTEND_DEPLOYMENT].includes(mode)) throw new Error('Set CLOUDFLARE_DEPLOYMENT_MODE to full, relay-only or frontend.');
  return mode;
}
export function readDeploymentMode(env) { return validateMode(env.CLOUDFLARE_DEPLOYMENT_MODE || FULL_DEPLOYMENT); }
export function validateReleaseVersion(version) {
  if (typeof version !== 'string' || !RELEASE_VERSION_PATTERN.test(version)) {
    throw new Error(`Invalid release version ${JSON.stringify(version)} (expected vX.Y.Z without leading zeroes).`);
  }
  return version;
}
// Classify deployment build origin from objective inputs (bundle manifest,
// prebuilt frontend artifact directory, or local source checkout) rather than
// assuming every non-bundle run comes from the `main` branch.
export function resolveDeploymentMetadata({ mode, manifest = null, env = {} }) {
  validateMode(mode);
  const webArtifact = env.WINDSHARE_WEB_ARTIFACT?.trim() || '';
  if (manifest && webArtifact) {
    throw new Error('Cannot combine WINDSHARE_CLOUDFLARE_BUNDLE and WINDSHARE_WEB_ARTIFACT.');
  }
  const envVersion = env.WINDSHARE_RELEASE_VERSION?.trim() || '';
  if (envVersion) {
    validateReleaseVersion(envVersion);
    if (manifest && manifest.version !== envVersion) {
      throw new Error(`WINDSHARE_RELEASE_VERSION (${envVersion}) does not match bundle version (${manifest.version}).`);
    }
  }
  const build = manifest
    ? PREBUILT_BUILD
    : mode === FRONTEND_DEPLOYMENT && webArtifact
      ? ARTIFACT_BUILD
      : SOURCE_BUILD;
  const version = manifest?.version ?? (envVersion || null);
  const revision = manifest?.revision ?? (env.WIND_BUILD_REVISION?.trim() || env.GITHUB_SHA?.trim() || null);
  return {
    build,
    version,
    revision,
    webArtifact: mode === FRONTEND_DEPLOYMENT ? webArtifact : '',
  };
}
export function relayConfig(
  host,
  inputs,
  mode = FULL_DEPLOYMENT,
  state,
  { prebuilt = false, main = RELAY_ENTRY, assetsDirectory = FRONTEND_DIRECTORY } = {},
) {
  validateMode(mode);
  // Relay Worker configs inherit host Durable Objects and migrations;
  // frontend-only deployments have distinct inputs and must use frontendConfig().
  if (mode === FRONTEND_DEPLOYMENT) {
    throw new Error('Frontend deployments must use frontendConfig() instead of relayConfig().');
  }
  const config = {
    ...host, main, name: inputs.workerName, account_id: inputs.accountId,
    workers_dev: inputs.route.kind === 'workers-dev', preview_urls: false,
    routes: inputs.route.kind === 'custom-domain'
      ? [inputs.route.hostname, inputs.route.consoleHostname].map(pattern => ({ pattern, zone_id: inputs.route.zoneId, custom_domain: true })) : [],
  };
  if (prebuilt) delete config.build;
  if (state) config.vars = { ...host.vars, RELAY_URL: state.endpoint, CONSOLE_ORIGIN: state.consoleEndpoint,
    FRONTEND_URL: mode === FULL_DEPLOYMENT ? state.endpoint : '' };
  if (mode === FULL_DEPLOYMENT) config.assets = {
    directory: assetsDirectory, binding: 'ASSETS', not_found_handling: 'single-page-application', run_worker_first: true,
  };
  else delete config.assets;
  return config;
}
export function frontendConfig(inputs, directory = FRONTEND_DIRECTORY, { main = FRONTEND_ENTRY } = {}) {
  // An assets deployment must never inherit relay migrations, bindings or its Wasm build.
  return {
    name: inputs.workerName, account_id: inputs.accountId,
    main, compatibility_date: '2026-11-01',
    workers_dev: inputs.route.kind === 'workers-dev', preview_urls: false,
    routes: inputs.route.kind === 'custom-domain'
      ? [{ pattern: inputs.route.hostname, zone_id: inputs.route.zoneId, custom_domain: true },
        ...(inputs.route.saasHostname ? [{ pattern: `${inputs.route.saasHostname}/*`, zone_id: inputs.route.zoneId }] : [])] : [],
    ...(inputs.directory ? { kv_namespaces: [{ binding: 'DIRECTORY', id: inputs.directory }] } : {}),
    // Static page and download-manifest traffic must not consume Worker invocations or free quota.
    // Only directory validation, hosted installer delivery, /downloads/latest, and download redirects run the handler.
    assets: { directory, binding: 'ASSETS', not_found_handling: 'single-page-application',
      run_worker_first: ['/.well-known/windshare-network', '/get-wind.sh', '/downloads/*', '!/downloads/manifest.json'] },
    observability: { enabled: true },
  };
}
export function consoleConfig(host, inputs, state, { main = CONSOLE_ENTRY } = {}) {
  return {
    name: inputs.workerName + '-console', account_id: inputs.accountId, main,
    compatibility_date: host.compatibility_date, workers_dev: true, preview_urls: false,
    vars: { CONSOLE_ORIGIN: state.consoleEndpoint },
    services: [{ binding: 'RELAY', service: inputs.workerName }],
    observability: { enabled: true },
  };
}

export function managedTURNEnabled(env) {
  const value = env.CLOUDFLARE_TURN_ENABLED || 'true';
  if (!['true', 'false'].includes(value)) throw new Error('CLOUDFLARE_TURN_ENABLED must be true or false.');
  return value === 'true';
}

export function validateDeploymentInputs(env = {}, { requireToken = true } = {}) {
  const mode = readDeploymentMode(env);
  const inputs = mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  if (mode !== FRONTEND_DEPLOYMENT) managedTURNEnabled(env);
  if (requireToken && !env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  return { mode, inputs };
}

export function validateMainDeployInputs({ inputVersion = '', env = {} }) {
  // Reject any non-empty version string (including whitespace) so this matches the
  // workflow's `inputs.version != ''` verify-skip guard without ever bypassing verify.
  if (typeof inputVersion === 'string' ? inputVersion.length > 0 : Boolean(inputVersion)) {
    throw new Error('The version input is only supported when source is release.');
  }
  return validateDeploymentInputs(env);
}
