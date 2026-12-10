import {
  FRONTEND_DEPLOYMENT,
  managedTURNEnabled,
  readDeploymentMode,
} from './configuration.mjs';
import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';

export function validateDeploymentInputs(
  env = {},
  { requireToken = true } = {},
) {
  const mode = readDeploymentMode(env);
  const inputs = mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  const turnEnabled = mode === FRONTEND_DEPLOYMENT ? false : managedTURNEnabled(env);
  if (requireToken && !env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  return { mode, inputs, turnEnabled };
}
