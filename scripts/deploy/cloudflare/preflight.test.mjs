import assert from 'node:assert/strict';
import test from 'node:test';
import {
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
} from './configuration.mjs';
import {
  AUTO_DEPLOY_MAIN_GUARD_REASON,
  MAIN_SOURCE,
  RELEASE_SOURCE,
  validateDeploymentInputs,
} from './preflight.mjs';

test('validateDeploymentInputs enforces mode, TURN, token, and source-specific version rules', () => {
  const baseEnv = {
    CLOUDFLARE_API_TOKEN: 'cf-token-value',
    CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
    CLOUDFLARE_WORKER_NAME: 'my-relay',
    WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
  };
  const full = validateDeploymentInputs({ ...baseEnv, INPUT_VERSION: 'ignored-without-source' });
  assert.equal(full.mode, FULL_DEPLOYMENT);
  assert.equal(full.turnEnabled, true);
  assert.equal(full.requestedVersion, null);

  // Domain validation must rely on the explicit version option rather than GitHub Actions INPUT_VERSION.
  assert.equal(
    validateDeploymentInputs({ ...baseEnv, INPUT_VERSION: 'v01.0.0' }, { source: RELEASE_SOURCE }).requestedVersion,
    null,
  );
  assert.equal(
    validateDeploymentInputs({ ...baseEnv, INPUT_VERSION: 'v0.1.10' }, { source: MAIN_SOURCE }).mode,
    FULL_DEPLOYMENT,
  );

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

  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_API_TOKEN: '' }), /CLOUDFLARE_API_TOKEN/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: 'invalid' }), /CLOUDFLARE_DEPLOYMENT_MODE/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_TURN_ENABLED: 'maybe' }), /CLOUDFLARE_TURN_ENABLED/);
  assert.throws(() => validateDeploymentInputs(baseEnv, { source: 'staging' }), /Invalid deployment source/);

  assert.equal(validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, version: '' }).mode, FULL_DEPLOYMENT);
  assert.equal(validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, version: '   ' }).requestedVersion, null);
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, version: 'v0.1.10' }),
    /only supported when source is release/,
  );
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: MAIN_SOURCE, version: ' v0.1.10 ' }),
    /only supported when source is release/,
  );

  assert.equal(validateDeploymentInputs(baseEnv, { version: '' }).requestedVersion, null);
  assert.equal(validateDeploymentInputs(baseEnv, { version: ' v0.1.10 ' }).requestedVersion, 'v0.1.10');
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { version: 'v01.0.0' }),
    /Invalid release version/,
  );

  assert.equal(validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, version: '' }).requestedVersion, null);
  assert.equal(validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, version: '   ' }).requestedVersion, null);
  assert.equal(
    validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, version: ' v0.1.10 ' }).requestedVersion,
    'v0.1.10',
  );
  assert.throws(
    () => validateDeploymentInputs(baseEnv, { source: RELEASE_SOURCE, version: 'v01.0.0' }),
    /Invalid release version/,
  );

  // Guard unpinned manual release deploys when CLOUDFLARE_AUTO_DEPLOY_MAIN=true,
  // while keeping explicit version pins, source=main, and non-true settings allowed.
  for (const emptyVersion of ['', '   ']) {
    assert.throws(
      () => validateDeploymentInputs(
        { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
        { source: RELEASE_SOURCE, version: emptyVersion },
      ),
      error => error instanceof Error &&
        error.reason === AUTO_DEPLOY_MAIN_GUARD_REASON &&
        /CLOUDFLARE_AUTO_DEPLOY_MAIN=true/.test(error.message) &&
        /source=main/.test(error.message),
    );
  }
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: RELEASE_SOURCE, version: 'v0.1.10' },
    ).requestedVersion,
    'v0.1.10',
  );
  assert.throws(
    () => validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: RELEASE_SOURCE, version: 'v01.0.0' },
    ),
    /Invalid release version/,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
      { source: MAIN_SOURCE, version: '' },
    ).mode,
    FULL_DEPLOYMENT,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'false' },
      { source: RELEASE_SOURCE, version: '' },
    ).requestedVersion,
    null,
  );
  assert.equal(
    validateDeploymentInputs(
      { ...baseEnv, CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true' },
    ).mode,
    FULL_DEPLOYMENT,
  );
});
