import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { posix } from 'node:path';
import test from 'node:test';
import { data, Evaluator, Lexer, Parser } from '@actions/expressions';
import { truthy } from '@actions/expressions/result';
import { parse } from 'yaml';

function workflow(filename) {
  return parse(readFileSync(new URL('../../../.github/workflows/' + filename, import.meta.url), 'utf8'));
}

const release = workflow('cloudflare-relay.yml');
const source = workflow('cloudflare-relay-main.yml');

function evaluate(expression, context) {
  const { tokens } = new Lexer(expression).lex();
  const tree = new Parser(tokens, Object.keys(context), []).parse();
  return new Evaluator(tree, JSON.parse(JSON.stringify(context), data.reviver)).evaluate();
}

// Only if: accepts an unwrapped expression. A literal group would serialize unrelated runs.
function expressionBody(value) {
  return value.trim().match(/^\$\{\{(.*)\}\}$/s)?.[1];
}

function enabled(condition, context) {
  if (typeof condition !== 'string') return condition ?? true;
  return truthy(evaluate(expressionBody(condition) ?? condition, context));
}

test('both workflows allow manual runs and only source filters main pushes by path', () => {
  for (const workflow of [release, source]) {
    assert.ok(Object.hasOwn(workflow.on, 'workflow_dispatch'));
    assert.deepEqual(workflow.on.push.branches, ['main']);
  }
  assert.equal(release.on.push.paths, undefined);
  assert.equal(release.on.push['paths-ignore'], undefined);
  function triggersSource(file) {
    const rule = source.on.push.paths.findLast(pattern => posix.matchesGlob(file, pattern.replace(/^!/, '')));
    return rule !== undefined && !rule.startsWith('!');
  }
  assert.ok(triggersSource('.github/workflows/cloudflare-relay-main.yml'));
  assert.ok(triggersSource('scripts/deploy/cloudflare/run.mjs'));
  assert.ok(triggersSource('web/src/main.tsx'));
  assert.ok(!triggersSource('README.md'));
  assert.ok(!triggersSource('scripts/deploy/cloudflare/release/fetch.mjs'));
  assert.ok(!triggersSource('scripts/deploy/cloudflare/smoke.mjs'));
});

test('verification and publication share one queue with manual rollbacks', () => {
  // Job-level queues would let a slow source build overtake a rollback.
  for (const { concurrency } of [release, source]) {
    assert.equal(concurrency.queue, 'max');
    assert.equal(concurrency['cancel-in-progress'] ?? false, false);
  }
  const runId = '731';
  const deploy = { group: 'cloudflare-relay', starts: true };
  const skip = { group: runId, starts: false };
  const rejectRef = { group: runId, starts: true };

  function check(setting, event, releaseRun, sourceRun, invalid = false) {
    const { manual = false, deleted = false, defaultBranch = 'main' } = event;
    const github = {
      event_name: manual ? 'workflow_dispatch' : 'push',
      event: { deleted, repository: { default_branch: defaultBranch } },
      ref: 'refs/heads/main',
      run_id: runId,
    };
    const context = { github, vars: { CLOUDFLARE_AUTO_DEPLOY: setting } };
    function decision(workflow, job) {
      const group = expressionBody(workflow.concurrency.group);
      assert.ok(group, 'workflow concurrency must select a group for each run');
      return {
        group: evaluate(group, context).coerceString(),
        starts: enabled(workflow.jobs[job].if, context),
      };
    }
    assert.deepEqual({
      releaseRun: decision(release, 'deploy-release'),
      sourceRun: decision(source, 'preflight-main'),
      invalid: enabled(release.jobs['invalid-auto-deploy'].if, context),
    }, { releaseRun, sourceRun, invalid }, JSON.stringify(context));
  }

  check('release', {}, deploy, skip);
  check('source', {}, skip, deploy);
  check(undefined, {}, skip, skip);
  check('main', {}, skip, skip, true);
  for (const channel of ['release', 'source']) {
    check(channel, { deleted: true }, skip, skip);
    check(channel, { defaultBranch: 'trunk' }, skip, skip);
  }
  check(undefined, { manual: true }, deploy, deploy);
  check('main', { manual: true }, deploy, deploy);
  // Manual dispatch from a non-default ref must fail visibly outside the deployment queue.
  check('source', { manual: true, defaultBranch: 'trunk' }, rejectRef, rejectRef);
});

// Bundle tests cover live state. Expose each output only after its step runs,
// so a stale step reference cannot silently suppress a required installation.
function releaseOperations(validate, recheck) {
  const steps = {};
  const operations = [];
  for (const step of release.jobs['deploy-release'].steps) {
    let operation;
    if (step.run?.includes('cloudflare/run.mjs')) {
      if (step.run.includes('--validate')) operation = 'validate';
      else if (step.run.includes('--api-only')) operation = 'api';
      else operation = 'apply';
    } else if (/\bnpm\b.*\bci\b/s.test(step.run)) {
      operation = 'install';
    } else if (step.uses?.startsWith('actions/cache/restore@')) {
      operation = 'restore';
    }
    if (!operation || !enabled(step.if, { steps })) continue;
    operations.push(operation);
    if (operation === 'validate' || operation === 'api') {
      steps[step.id] = { outputs: { execution: operation === 'validate' ? validate : recheck } };
    }
  }
  return operations;
}

test('unchanged releases, rollouts and TURN-only repairs skip Wrangler', () => {
  assert.deepEqual(releaseOperations('none'), ['validate']);
  assert.deepEqual(releaseOperations('api-only', 'none'), ['validate', 'api']);
  assert.deepEqual(releaseOperations('api-only', 'api-only'), ['validate', 'api']);
});

test('publication installs Wrangler before apply, including after an API-only recheck', () => {
  const publication = ['restore', 'install', 'apply'];
  assert.deepEqual(releaseOperations('api-only', 'wrangler'), ['validate', 'api', ...publication]);
  assert.deepEqual(releaseOperations('wrangler'), ['validate', ...publication]);
  // Manual runs and older bundles emit no execution output.
  assert.deepEqual(releaseOperations(), ['validate', ...publication]);
});
