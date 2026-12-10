import assert from 'node:assert/strict';
import test from 'node:test';
import {
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
} from './configuration.mjs';
import { validateDeploymentInputs } from './preflight.mjs';

test('validateDeploymentInputs enforces mode, TURN, token, and optional release version rules', () => {
  const baseEnv = {
    CLOUDFLARE_API_TOKEN: 'cf-token-value',
    CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'my-relay',
    WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
  };
  // Domain validation relies on the explicit version option rather than GitHub Actions INPUT_VERSION.
  const full = validateDeploymentInputs({ ...baseEnv, INPUT_VERSION: 'v01.0.0' });
  assert.equal(full.mode, FULL_DEPLOYMENT);
  assert.equal(full.turnEnabled, true);
  assert.equal(full.requestedVersion, null);

  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: RELAY_ONLY_DEPLOYMENT }).mode,
    RELAY_ONLY_DEPLOYMENT,
  );
  const frontend = validateDeploymentInputs({
    CLOUDFLARE_API_TOKEN: 'cf-token',
    CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'fe',
    CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT,
  });
  assert.equal(frontend.mode, FRONTEND_DEPLOYMENT);
  assert.equal(frontend.turnEnabled, false);

  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_API_TOKEN: '' }, { requireToken: false }).mode,
    FULL_DEPLOYMENT,
  );
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_API_TOKEN: '' }), /CLOUDFLARE_API_TOKEN/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: 'invalid' }), /CLOUDFLARE_DEPLOYMENT_MODE/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_TURN_ENABLED: 'maybe' }), /CLOUDFLARE_TURN_ENABLED/);

  assert.equal(validateDeploymentInputs(baseEnv, { version: '' }).requestedVersion, null);
  assert.equal(validateDeploymentInputs(baseEnv, { version: '   ' }).requestedVersion, null);
  assert.equal(validateDeploymentInputs(baseEnv, { version: ' v0.1.10 ' }).requestedVersion, 'v0.1.10');
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { version: 'v01.0.0' }),
    /Invalid release version/,
  );

  // Automatic main-source push settings must not interfere with manual release validation.
  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' }, { version: '' }).requestedVersion,
    null,
  );
  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' }, { version: 'v0.1.10' }).requestedVersion,
    'v0.1.10',
  );
});
