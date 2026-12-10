import assert from 'node:assert/strict';
import test from 'node:test';
import { isolatedChildEnv } from './child-env.mjs';

test('isolatedChildEnv allowlists OS runtime keys and drops CI, Cloudflare, and WindShare env vars regardless of casing', () => {
  const baseEnv = {
    Path: 'C:\\Windows\\system32',
    SystemRoot: 'C:\\Windows',
    HOME: '/home/runner',
    TMPDIR: '/tmp',
    GITHUB_ACTIONS: 'true',
    github_actions: 'true',
    GITHUB_OUTPUT: '/tmp/github-output',
    GITHUB_RUN_ID: '12345',
    GITHUB_SHA: '0'.repeat(40),
    GITHUB_STEP_SUMMARY: '/tmp/summary',
    CLOUDFLARE_API_TOKEN: 'secret-token',
    CLOUDFLARE_DEPLOYMENT_MODE: 'invalid',
    CLOUDFLARE_RELAY_DOMAIN: 'relay.example.com',
    CLOUDFLARE_TURN_ENABLED: 'invalid',
    DIRECTORY_KV_ID: 'not-a-kv-id',
    WINDSHARE_WEB_ARTIFACT: '/tmp/web',
    WINDSHARE_RELEASE_VERSION: 'v9.9.9',
    WINDSHARE_OWNER_PASSWORD: 'ambient-password',
    WIND_BUILD_REVISION: 'f'.repeat(40),
    INPUT_VERSION: 'v01.0.0',
    GH_TOKEN: 'ghs_secret',
  };

  assert.deepEqual(
    isolatedChildEnv({ CLOUDFLARE_API_TOKEN: 'test-token' }, baseEnv),
    {
      Path: 'C:\\Windows\\system32',
      SystemRoot: 'C:\\Windows',
      HOME: '/home/runner',
      TMPDIR: '/tmp',
      CLOUDFLARE_API_TOKEN: 'test-token',
    },
  );
});

test('isolatedChildEnv shadows base keys case-insensitively when overridden or omitted', () => {
  const baseEnv = {
    Path: 'C:\\Windows\\system32',
    SystemRoot: 'C:\\Windows',
    TEMP: 'C:\\Temp',
  };

  assert.deepEqual(
    isolatedChildEnv({ PATH: '', CI: 'true', TEMP: undefined }, baseEnv),
    {
      SystemRoot: 'C:\\Windows',
      PATH: '',
      CI: 'true',
    },
  );
});
