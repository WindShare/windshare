import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { parse } from 'yaml';

const workflow = new URL('../../../.github/workflows/release.yml', import.meta.url);
const { jobs } = parse(readFileSync(workflow, 'utf8'));
const [dispatch, , revision] = jobs.release.steps;

test('resolve and publish use the same trusted workflow revision before running repository code', () => {
  for (const job of [jobs.release, jobs.publish]) {
    assert.equal(job.env.DEFAULT_BRANCH, '${{ github.event.repository.default_branch }}');
    assert.equal(job.env.WORKFLOW_REF, '${{ github.ref }}');
    assert.equal(job.env.WORKFLOW_SHA, '${{ github.workflow_sha }}');
    const checkouts = job.steps.filter(step => step.uses?.startsWith('actions/checkout@'));
    assert.equal(checkouts.length, 1);
    const [checkout] = checkouts;
    assert.deepEqual(job.steps.slice(0, 3), [dispatch, checkout, revision]);
    assert.equal(checkout.with.ref, '${{ github.workflow_sha }}');
    assert.equal(checkout.with['fetch-depth'], 0);
    assert.equal(checkout.with['persist-credentials'], job === jobs.publish);
  }
});

test('a retry accepts a newer branch tip but rejects a changed checkout or withdrawn workflow', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'windshare-release-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
  // On Windows the first bash on PATH can be the WSL launcher.
  const bash = process.platform === 'win32' ? join(dirname(git('var', 'GIT_SHELL_PATH')), 'bash.exe') : 'bash';
  const branch = 'trunk';
  const ref = 'refs/heads/' + branch;
  const remote = 'refs/remotes/origin/' + branch;
  function check(step, sha, workflowRef = ref) {
    const env = { ...process.env, DEFAULT_BRANCH: branch, WORKFLOW_REF: workflowRef, WORKFLOW_SHA: sha };
    const result = spawnSync(bash, ['-c', step.run], { cwd, env, encoding: 'utf8' });
    assert.ifError(result.error);
    return result.status;
  }

  git('init', '--quiet');
  function commit(message) {
    git('-c', 'user.name=Test', '-c', 'user.email=test@example.invalid',
      'commit', '--quiet', '--no-gpg-sign', '--allow-empty', '-m', message);
    return git('rev-parse', 'HEAD');
  }
  const pinned = commit('dispatch');
  const tip = commit('advance');
  git('update-ref', remote, tip);
  assert.equal(check(dispatch, pinned), 0);
  assert.equal(check(dispatch, pinned, 'refs/heads/side'), 1);
  assert.equal(check(dispatch, pinned, 'refs/tags/trunk'), 1);
  assert.equal(check(revision, pinned), 1);
  git('checkout', '--quiet', '--detach', pinned);
  assert.equal(check(revision, pinned), 0);
  git('update-ref', remote, pinned);
  git('checkout', '--quiet', '--detach', tip);
  assert.equal(check(revision, tip), 1);
});
