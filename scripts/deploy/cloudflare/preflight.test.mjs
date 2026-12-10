import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
  SOURCE_BUILD,
} from './configuration.mjs';
import { validateDeploymentInputs } from './preflight.mjs';

const runScript = join(dirname(fileURLToPath(import.meta.url)), 'run.mjs');
const baseEnv = {
  CLOUDFLARE_API_TOKEN: 'cf-token-value',
  CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
  CLOUDFLARE_WORKER_NAME: 'my-relay',
  WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
};

function cleanChildEnv(overrides = {}) {
  const env = { ...process.env };
  for (const key of [
    'WINDSHARE_WEB_ARTIFACT',
    'WINDSHARE_RELEASE_VERSION',
    'CLOUDFLARE_DEPLOYMENT_MODE',
    'CLOUDFLARE_RELAY_DOMAIN',
    'CLOUDFLARE_FRONTEND_DOMAIN',
    'CLOUDFLARE_FRONTEND_SAAS_HOST',
    'CLOUDFLARE_CONSOLE_DOMAIN',
    'CLOUDFLARE_ZONE_ID',
    'CLOUDFLARE_TURN_ENABLED',
    'CLOUDFLARE_AUTO_DEPLOY_MAIN',
    'INPUT_VERSION',
    'GITHUB_ACTIONS',
    'GITHUB_OUTPUT',
  ]) {
    delete env[key];
  }
  return { ...env, ...baseEnv, ...overrides };
}

test('validateDeploymentInputs enforces mode, TURN, and token rules without reading workflow release inputs', () => {
  // Release version selection belongs to release/fetch.mjs, not deployment input preflight.
  const full = validateDeploymentInputs({
    ...baseEnv,
    INPUT_VERSION: 'v01.0.0',
    CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
  });
  assert.equal(full.mode, FULL_DEPLOYMENT);
  assert.equal(full.turnEnabled, true);
  assert.equal(Object.hasOwn(full, 'requestedVersion'), false);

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
});

test('run.mjs --validate validates preflight inputs, emits build metadata, masks secrets, writes GITHUB_OUTPUT, and enforces strict flags', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-preflight-test-'));
  try {
    const fullOutputPath = join(workDir, 'full-github-output');
    const validFull = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv({
        GITHUB_ACTIONS: 'true',
        GITHUB_OUTPUT: fullOutputPath,
        CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
        INPUT_VERSION: 'v01.0.0',
      }),
    });
    assert.equal(validFull.status, 0, validFull.stderr);
    const fullLines = validFull.stdout.trim().split(/\r?\n/);
    assert.ok(fullLines.some(line => line === `::add-mask::${baseEnv.WINDSHARE_OWNER_PASSWORD}`));
    assert.ok(fullLines.some(line => line === `::add-mask::${baseEnv.CLOUDFLARE_WORKER_NAME}`));
    const fullLog = JSON.parse(fullLines.at(-1));
    assert.equal(fullLog.event, 'deployment_inputs_validated');
    assert.equal(fullLog.mode, FULL_DEPLOYMENT);
    assert.equal(fullLog.build, SOURCE_BUILD);
    assert.equal(Object.hasOwn(fullLog, 'source'), false);
    assert.equal(Object.hasOwn(fullLog, 'version'), false);
    assert.equal(await readFile(fullOutputPath, 'utf8'), 'mode=full\n');

    const relayOnlyOutputPath = join(workDir, 'relay-only-github-output');
    const validRelayOnly = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv({
        GITHUB_OUTPUT: relayOnlyOutputPath,
        CLOUDFLARE_DEPLOYMENT_MODE: RELAY_ONLY_DEPLOYMENT,
        INPUT_VERSION: ' v0.1.10 ',
      }),
    });
    assert.equal(validRelayOnly.status, 0, validRelayOnly.stderr);
    const relayOnlyLog = JSON.parse(validRelayOnly.stdout.trim());
    assert.equal(relayOnlyLog.event, 'deployment_inputs_validated');
    assert.equal(relayOnlyLog.mode, RELAY_ONLY_DEPLOYMENT);
    assert.equal(relayOnlyLog.build, SOURCE_BUILD);
    assert.equal(Object.hasOwn(relayOnlyLog, 'source'), false);
    assert.equal(Object.hasOwn(relayOnlyLog, 'version'), false);
    assert.equal(await readFile(relayOnlyOutputPath, 'utf8'), 'mode=relay-only\n');

    const missingToken = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv({ CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: 'v01.0.0' }),
    });
    assert.equal(missingToken.status, 1);
    assert.equal(JSON.parse(missingToken.stderr).event, 'deployment_inputs_invalid');
    assert.match(missingToken.stderr, /CLOUDFLARE_API_TOKEN/);

    const deployIgnoresInputVersion = spawnSync(process.execPath, [runScript], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv({ CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: 'v01.0.0' }),
    });
    assert.equal(deployIgnoresInputVersion.status, 1);
    const deployError = JSON.parse(deployIgnoresInputVersion.stderr);
    assert.equal(deployError.event, 'deployment_failed');
    assert.match(deployError.message, /CLOUDFLARE_API_TOKEN/);

    const unknownValidateFlag = spawnSync(process.execPath, [runScript, '--validate', '--unknown-flag'], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv(),
    });
    assert.equal(unknownValidateFlag.status, 1);
    assert.equal(JSON.parse(unknownValidateFlag.stderr).event, 'deployment_inputs_invalid');

    const unknownRunFlag = spawnSync(process.execPath, [runScript, '--unknown-flag'], {
      encoding: 'utf8',
      windowsHide: true,
      env: cleanChildEnv(),
    });
    assert.equal(unknownRunFlag.status, 1);
    assert.equal(JSON.parse(unknownRunFlag.stderr).event, 'deployment_failed');
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
