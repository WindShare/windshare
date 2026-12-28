import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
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
import { isolatedChildEnv } from './release/child-env.mjs';

const runScript = join(dirname(fileURLToPath(import.meta.url)), 'run.mjs');
const baseEnv = {
  CLOUDFLARE_API_TOKEN: 'cf-token-value',
  CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
  CLOUDFLARE_WORKER_NAME: 'my-relay',
  WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
};

function runCLI(args, overrides = {}) {
  return spawnSync(process.execPath, [runScript, ...args], {
    encoding: 'utf8',
    windowsHide: true,
    env: isolatedChildEnv({ ...baseEnv, ...overrides }),
  });
}

test('validateDeploymentInputs enforces mode, TURN, and token rules without reading workflow release inputs', () => {
  // Release version selection belongs to release/fetch.mjs, not deployment input preflight.
  const full = validateDeploymentInputs({
    ...baseEnv,
    INPUT_VERSION: 'v01.0.0',
    CLOUDFLARE_AUTO_DEPLOY: 'release',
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

test('source preflight masks Worker names without handing the mode back to Actions', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-preflight-test-'));
  try {
    const output = join(workDir, 'github-output');
    await writeFile(output, '');
    for (const { worker, setting, event } of [
      { worker: 'relay', setting: RELAY_ONLY_DEPLOYMENT, event: 'push' },
      { worker: 'full', event: 'workflow_dispatch' },
    ]) {
      const run = runCLI(['--validate'], {
        GITHUB_ACTIONS: 'true',
        GITHUB_EVENT_NAME: event,
        GITHUB_OUTPUT: output,
        CLOUDFLARE_WORKER_NAME: worker,
        CLOUDFLARE_DEPLOYMENT_MODE: setting,
        CLOUDFLARE_AUTO_DEPLOY: 'source',
        INPUT_VERSION: 'v01.0.0',
      });
      assert.equal(run.status, 0, run.stderr);
      const lines = run.stdout.trim().split(/\r?\n/);
      assert.ok(lines.includes(`::add-mask::${baseEnv.WINDSHARE_OWNER_PASSWORD}`));
      assert.ok(lines.includes(`::add-mask::${worker}`));
      const log = JSON.parse(lines.at(-1));
      assert.equal(log.event, 'deployment_inputs_validated');
      assert.equal(log.mode, setting ?? FULL_DEPLOYMENT);
      assert.equal(log.build, SOURCE_BUILD);
      assert.equal(Object.hasOwn(log, 'source'), false);
      assert.equal(Object.hasOwn(log, 'version'), false);
      assert.equal(await readFile(output, 'utf8'), '');
    }
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});

test('preflight and deployment reject missing tokens and unknown flags', () => {
  for (const { args, event } of [
    { args: ['--validate'], event: 'deployment_inputs_invalid' },
    { args: [], event: 'deployment_failed' },
  ]) {
    const missingToken = runCLI(args, { CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: 'v01.0.0' });
    assert.equal(missingToken.status, 1);
    const error = JSON.parse(missingToken.stderr);
    assert.equal(error.event, event);
    assert.match(error.message, /CLOUDFLARE_API_TOKEN/);

    const unknownFlag = runCLI([...args, '--unknown-flag']);
    assert.equal(unknownFlag.status, 1);
    assert.equal(JSON.parse(unknownFlag.stderr).event, event);
  }
});
