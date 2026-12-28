import assert from 'node:assert/strict';
import test from 'node:test';
import { replacementRun } from './queue.mjs';

const env = {
  GITHUB_EVENT_NAME: 'push', GITHUB_RUN_ID: '101', GITHUB_API_URL: 'https://api.github.com',
  GITHUB_REPOSITORY: 'fork/windshare', GH_TOKEN: 'runner-token',
};
const running = { run_id: 101, status: 'in_progress' };
const waiting = { run_id: 102, status: 'pending' };
const queue = (...members) => async (url, options) => {
  assert.equal(url, 'https://api.github.com/repos/fork/windshare/actions/concurrency_groups/cloudflare-relay');
  assert.equal(options.headers.Authorization, 'Bearer runner-token');
  assert.equal(options.redirect, 'error');
  return Response.json({ group_members: members });
};

test('a newer queued deployment supersedes automatic work but never a manual rollback', async () => {
  assert.equal(await replacementRun(env, queue(running, waiting)), waiting.run_id);
  assert.equal(await replacementRun({ ...env, GITHUB_EVENT_NAME: 'workflow_dispatch' },
    () => assert.fail('manual dispatch must not depend on queue access')), null);
});

test('only newer, waiting workflows in the active deployment group count as replacements', async () => {
  assert.equal(await replacementRun(env, queue(running)), null);
  assert.equal(await replacementRun(env, queue(waiting)), null);
  assert.equal(await replacementRun(env, queue(running, { ...waiting, run_id: 90 },
    { ...waiting, job_id: 42 }, { ...waiting, status: 'completed' })), null);
});
