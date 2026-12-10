import {
  FRONTEND_DEPLOYMENT,
  managedTURNEnabled,
  readDeploymentMode,
  validateReleaseVersion,
} from './configuration.mjs';
import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';

export function validateDeploymentInputs(
  env = {},
  { version = '', requireToken = true } = {},
) {
  const normalizedVersion = typeof version === 'string'
    ? version.trim()
    : String(version ?? '').trim();
  const requestedVersion = normalizedVersion
    ? validateReleaseVersion(normalizedVersion)
    : null;
  const mode = readDeploymentMode(env);
  const inputs = mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  const turnEnabled = mode === FRONTEND_DEPLOYMENT ? false : managedTURNEnabled(env);
  if (requireToken && !env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  return { mode, inputs, turnEnabled, requestedVersion };
}
