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
} from './configuration.mjs';
import { validateDeploymentInputs } from './preflight.mjs';

const runScript = join(dirname(fileURLToPath(import.meta.url)), 'run.mjs');
const baseEnv = {
  CLOUDFLARE_API_TOKEN: 'cf-token-value',
  CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
  CLOUDFLARE_WORKER_NAME: 'my-relay',
  WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
};

test('validateDeploymentInputs enforces mode, TURN, token, and optional release version rules', () => {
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

test('run.mjs --validate validates preflight inputs, masks secrets, writes GITHUB_OUTPUT, and enforces strict flags', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-preflight-test-'));
  try {
    const unpinnedOutputPath = join(workDir, 'unpinned-github-output');
    const validUnpinned = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: {
        ...process.env,
        ...baseEnv,
        GITHUB_ACTIONS: 'true',
        GITHUB_OUTPUT: unpinnedOutputPath,
        CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
        INPUT_VERSION: '   ',
      },
    });
    assert.equal(validUnpinned.status, 0, validUnpinned.stderr);
    const unpinnedLines = validUnpinned.stdout.trim().split(/\r?\n/);
    assert.ok(unpinnedLines.some(line => line === `::add-mask::${baseEnv.WINDSHARE_OWNER_PASSWORD}`));
    assert.ok(unpinnedLines.some(line => line === `::add-mask::${baseEnv.CLOUDFLARE_WORKER_NAME}`));
    const unpinnedLog = JSON.parse(unpinnedLines.at(-1));
    assert.equal(unpinnedLog.event, 'deployment_inputs_validated');
    assert.equal(unpinnedLog.mode, 'full');
    assert.equal(Object.hasOwn(unpinnedLog, 'source'), false);
    assert.equal(Object.hasOwn(unpinnedLog, 'build'), false);
    assert.equal(Object.hasOwn(unpinnedLog, 'version'), false);
    assert.equal(await readFile(unpinnedOutputPath, 'utf8'), 'mode=full\n');

    const pinnedOutputPath = join(workDir, 'pinned-github-output');
    const validPinned = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: {
        ...process.env,
        ...baseEnv,
        GITHUB_OUTPUT: pinnedOutputPath,
        CLOUDFLARE_DEPLOYMENT_MODE: 'relay-only',
        CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
        INPUT_VERSION: ' v0.1.10 ',
      },
    });
    assert.equal(validPinned.status, 0, validPinned.stderr);
    const pinnedLog = JSON.parse(validPinned.stdout.trim());
    assert.equal(pinnedLog.event, 'deployment_inputs_validated');
    assert.equal(pinnedLog.mode, 'relay-only');
    assert.equal(pinnedLog.version, 'v0.1.10');
    assert.equal(Object.hasOwn(pinnedLog, 'source'), false);
    assert.equal(Object.hasOwn(pinnedLog, 'build'), false);
    assert.equal(await readFile(pinnedOutputPath, 'utf8'), 'mode=relay-only\n');

    const invalidVersion = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, INPUT_VERSION: 'v01.0.0' },
    });
    assert.equal(invalidVersion.status, 1);
    assert.equal(JSON.parse(invalidVersion.stderr).event, 'deployment_inputs_invalid');
    assert.match(invalidVersion.stderr, /Invalid release version/);

    const missingToken = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: '' },
    });
    assert.equal(missingToken.status, 1);
    assert.equal(JSON.parse(missingToken.stderr).event, 'deployment_inputs_invalid');
    assert.match(missingToken.stderr, /CLOUDFLARE_API_TOKEN/);

    // Real deploy execution ignores INPUT_VERSION (validates credentials/inputs without reading workflow_dispatch version).
    const deployIgnoresInputVersion = spawnSync(process.execPath, [runScript], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: 'v01.0.0' },
    });
    assert.equal(deployIgnoresInputVersion.status, 1);
    const deployError = JSON.parse(deployIgnoresInputVersion.stderr);
    assert.equal(deployError.event, 'deployment_failed');
    assert.match(deployError.message, /CLOUDFLARE_API_TOKEN/);

    const unknownValidateFlag = spawnSync(process.execPath, [runScript, '--validate', '--unknown-flag'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(unknownValidateFlag.status, 1);
    assert.equal(JSON.parse(unknownValidateFlag.stderr).event, 'deployment_inputs_invalid');

    const unknownRunFlag = spawnSync(process.execPath, [runScript, '--unknown-flag'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(unknownRunFlag.status, 1);
    assert.equal(JSON.parse(unknownRunFlag.stderr).event, 'deployment_failed');
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
