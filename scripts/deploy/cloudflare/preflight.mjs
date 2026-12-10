import {
  FRONTEND_DEPLOYMENT,
  managedTURNEnabled,
  readDeploymentMode,
  validateReleaseVersion,
} from './configuration.mjs';
import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';

export const RELEASE_SOURCE = 'release';
export const MAIN_SOURCE = 'main';
export const DEPLOYMENT_SOURCES = new Set([RELEASE_SOURCE, MAIN_SOURCE]);
export const AUTO_DEPLOY_MAIN_GUARD_REASON = 'auto_deploy_main_release_guard';

export function validateDeploymentInputs(
  env = {},
  { source = null, version = '', requireToken = true } = {},
) {
  if (source !== null && !DEPLOYMENT_SOURCES.has(source)) {
    throw new Error(`Invalid deployment source ${JSON.stringify(source)} (expected ${RELEASE_SOURCE} or ${MAIN_SOURCE}).`);
  }
  const normalizedVersion = typeof version === 'string'
    ? version.trim()
    : String(version ?? '').trim();
  if (source === MAIN_SOURCE && normalizedVersion) {
    throw new Error('The version input is only supported when source is release.');
  }
  const requestedVersion = source === RELEASE_SOURCE && normalizedVersion
    ? validateReleaseVersion(normalizedVersion)
    : null;
  // Forks opted into automatic main-branch pushes can easily click Run workflow
  // with default source=release after rotating secrets or toggling mode; fail
  // fast instead of silently downgrading to an older release bundle, while
  // still allowing explicit version pins for intentional rollbacks.
  if (source === RELEASE_SOURCE && !requestedVersion && env.CLOUDFLARE_AUTO_DEPLOY_MAIN === 'true') {
    throw Object.assign(
      new Error(
        'CLOUDFLARE_AUTO_DEPLOY_MAIN=true automatically deploys main on push; ' +
        'select source=main to redeploy main, specify an explicit release version (vX.Y.Z) to pin or roll back, ' +
        'or unset CLOUDFLARE_AUTO_DEPLOY_MAIN to deploy the latest published release.',
      ),
      { reason: AUTO_DEPLOY_MAIN_GUARD_REASON },
    );
  }
  const mode = readDeploymentMode(env);
  const inputs = mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  const turnEnabled = mode === FRONTEND_DEPLOYMENT ? false : managedTURNEnabled(env);
  if (requireToken && !env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  return { mode, inputs, turnEnabled, requestedVersion };
}
