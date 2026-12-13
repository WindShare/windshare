import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import {
  appendFileSync, chmodSync, existsSync, readFileSync, readdirSync, renameSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { basename, join } from 'node:path';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { fixture, preflightRejected, quiet, rollbackFailed, setupFailed } from './installer-fixture.mjs';

const abruptExit = 89;

function buildInterruptedSetup(root, name = 'interrupted') {
  const script = join(root, 'test.iss');
  // Bypass normal cleanup to exercise the actual journal on both sides of the selector switch.
  const source = readFileSync(script, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=' + name);
  writeFileSync(script, source.replace(/#include "([^"]+activation\.iss)"/u, (_, path) =>
    "procedure ExitFixture(Code: LongWord); external 'ExitProcess@kernel32.dll stdcall';\n" +
    "procedure InterruptAt(Point: String);\nbegin\n" +
    "  if ExpandConstant('{param:CUT|}') = Point then ExitFixture(" + abruptExit + ");\nend;\n" +
    readFileSync(path, 'utf8')
      .replace('Result := SwitchRuntime(Failure);', "InterruptAt('launcher'); $&")
      .replace('RecordPublication(PublicationInProgress)', "((ExpandConstant('{param:CUT|}') <> 'record') and $&)")
      .replace('if ReplaceSelector(', "InterruptAt('before'); $&")
      .replace('Result := cfNone;', "begin InterruptAt('after'); $& end;")));
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);
  return join(root, name + '.exe');
}

export function verifyInterruptedLauncher(t) {
  const { app, root, build, dir, install, pending, problem, selector } = fixture(t);
  const invalid = build('2.1.0.0', 'invalid');
  const next = build('2.0.0.0', 'good');
  const interrupted = buildInterruptedSetup(root);

  install(build('1.0.0.0', 'initial'));
  const previous = dir();
  const launcher = join(app, 'windshare.exe');
  const replacement = readFileSync(launcher);
  const original = Buffer.concat([replacement, Buffer.from('old launcher')]);
  writeFileSync(launcher, original);
  unlinkSync(join(previous, 'windshare.exe'));
  const denied = problem(install(interrupted, setupFailed, '/CUT=record'));
  assert.equal(denied.reason, 'publication_record_failed');
  assert.equal(denied.recovery, 'restored');
  assert.deepEqual(readFileSync(launcher), original);
  assert.equal(dir(), previous);
  assert.ok(!existsSync(pending));

  install(interrupted, abruptExit, '/CUT=before');
  assert.equal(dir(), previous);
  assert.deepEqual(readFileSync(launcher), replacement);
  const snapshot = readFileSync(pending, 'utf8');
  const backup = join(app, 'versions', snapshot.split(/\r?\n/u)[1], 'launcher.previous');
  assert.deepEqual(readFileSync(backup), original);

  // A later failed probe must not consume the outstanding rollback.
  writeFileSync(backup, 'damaged');
  const damaged = problem(install(invalid, rollbackFailed));
  assert.equal(damaged.recovery, 'launcher_failed');
  assert.equal(damaged.recovery_step, 'verify_launcher_backup');
  assert.deepEqual(readFileSync(launcher), replacement);
  assert.equal(readFileSync(pending, 'utf8'), snapshot);
  writeFileSync(backup, original);
  writeFileSync(launcher, 'external edit');
  assert.equal(problem(install(invalid, rollbackFailed)).recovery_step, 'launcher_changed');
  assert.equal(readFileSync(launcher, 'utf8'), 'external edit');

  writeFileSync(launcher, replacement);
  assert.equal(problem(install(invalid, setupFailed)).recovery, 'restored');
  assert.deepEqual(readFileSync(launcher), original);
  assert.ok(!existsSync(pending));
  // A second interruption between restoring the file and clearing the journal
  // must leave the already recovered launcher alone.
  writeFileSync(pending, snapshot);
  assert.equal(problem(install(invalid, setupFailed)).recovery, 'unchanged');
  assert.deepEqual(readFileSync(launcher), original);

  unlinkSync(launcher);
  chmodSync(selector, 0o444);
  try {
    assert.equal(problem(install(next, setupFailed)).recovery, 'removed');
    assert.ok(!existsSync(launcher));
  } finally { chmodSync(selector, 0o666); }
  install(next);
  assert.deepEqual(readFileSync(launcher), replacement);
  assert.ok(!existsSync(backup));
}

export function verifyLauncherRepairs(t) {
  const { app, root, build, dir, install, pending, problem, selector, uninstallKey } = fixture(t);
  const launcher = join(app, 'windshare.exe');
  const staged = join(root, 'stage', 'windshare.exe');
  const initial = build('1.0.0.0', 'initial');
  appendFileSync(staged, 'second launcher');
  const next = build('2.0.0.0', 'next');
  const interrupted = buildInterruptedSetup(root);
  appendFileSync(staged, 'third launcher');
  const third = build('3.0.0.0', 'third');
  const interruptedThird = buildInterruptedSetup(root, 'interrupted-third');
  const invalid = build('3.1.0.0', 'invalid');

  install(initial);
  const previous = dir();
  const original = readFileSync(launcher);
  install(interrupted, abruptExit, '/CUT=before');
  const replacement = readFileSync(launcher);
  assert.notDeepEqual(replacement, original);
  const versions = join(app, 'versions');
  const retainedVersions = readdirSync(versions);

  // Block both recovery and publication. Neither a no-op nor a failed rename
  // may promote the interrupted launcher to the rollback target.
  chmodSync(launcher, 0o444);
  chmodSync(selector, 0o444);
  try {
    for (const [setup, reason, ...args] of [
      [interrupted, 'publication_record_failed', '/CUT=record'],
      [next, 'selector_replace_failed'],
      [third, 'launcher_replace_failed'],
    ]) {
      const failure = problem(install(setup, rollbackFailed, ...args));
      assert.equal(failure.reason, reason);
      assert.equal(failure.recovery, 'launcher_failed');
      assert.ok(existsSync(pending));
      assert.deepEqual(readdirSync(versions), retainedVersions);
    }
  } finally {
    chmodSync(launcher, 0o666);
    chmodSync(selector, 0o666);
  }
  assert.equal(problem(install(invalid, setupFailed)).recovery, 'restored');
  assert.deepEqual(readFileSync(launcher), original);
  assert.ok(!existsSync(pending));

  install(interrupted, abruptExit, '/CUT=before');
  const backup = join(app, 'versions', readFileSync(pending, 'utf8').split(/\r?\n/u)[1], 'launcher.previous');
  writeFileSync(backup, 'damaged');
  chmodSync(selector, 0o444);
  try {
    const failure = problem(install(third, rollbackFailed));
    assert.equal(failure.reason, 'selector_replace_failed');
    assert.equal(failure.recovery_step, 'verify_launcher_backup');
    assert.deepEqual(readFileSync(launcher), replacement);
    assert.equal(dir(), previous);
  } finally { chmodSync(selector, 0o666); }

  // A second crash leaves both swaps to undo once the original backup is available.
  install(interruptedThird, abruptExit, '/CUT=before');
  assert.deepEqual(readFileSync(launcher), readFileSync(staged));
  writeFileSync(backup, original);
  assert.equal(problem(install(invalid, setupFailed)).recovery, 'restored');
  assert.deepEqual(readFileSync(launcher), original);
  assert.ok(!existsSync(pending));

  // An unchanged launcher can still commit a fresh generation. A crash before
  // registry mirroring must replay that publication even with recovery blocked.
  install(interrupted, abruptExit, '/CUT=before');
  chmodSync(launcher, 0o444);
  try { install(interrupted, abruptExit, '/CUT=after'); } finally { chmodSync(launcher, 0o666); }
  assert.notEqual(dir(), previous);
  install(initial, preflightRejected);
  const published = execFileSync('reg.exe', ['query', uninstallKey, '/v', 'WindSharePublishedGeneration', '/reg:64'], quiet);
  assert.equal(published.toString().trim().split(/\s+/u).at(-1), basename(dir()));
  install(next);
  assert.deepEqual(readFileSync(launcher), replacement);
  assert.ok(!existsSync(pending));
  assert.deepEqual(readdirSync(versions), [basename(dir())]);
}

export function verifySelectorRecovery(t) {
  const { app, root, build, install, selector, pending, assertDesktopTask } = fixture(t);
  const older = build('1.0.0.0', 'older');
  const setup = build('2.0.0.0', 'good');
  const interrupted = buildInterruptedSetup(root);
  const launcher = join(app, 'windshare.exe');

  install(interrupted, abruptExit, '/CUT=launcher', '/MERGETASKS=desktopicon');
  assert.ok(!existsSync(selector) && existsSync(launcher));
  const first = install(setup);
  assert.match(first, /event=desktop_recovery\b.*recovery=removed\b/u);
  assert.match(first, /event=desktop_completed\b.*action=install\b/u);
  assertDesktopTask(false);

  unlinkSync(selector);
  appendFileSync(launcher, 'installed launcher');
  install(interrupted, abruptExit, '/CUT=launcher', '/MERGETASKS=desktopicon');
  assert.match(install(older, preflightRejected), /reason=downgrade\b/u);
  assertDesktopTask(false);
  assert.match(install(setup), /event=desktop_completed\b.*action=repair\b/u);
  assert.ok(!existsSync(pending));

  // Rebuilding a missing folder also starts from registry history alone.
  install(older, 0, '/ALLOWDOWNGRADE=1');
  const backup = join(root, 'original');
  renameSync(app, backup);
  try {
    install(interrupted, abruptExit, '/CUT=launcher', '/REPLACEUNAVAILABLE=1');
    assert.ok(!existsSync(selector));
    assert.match(install(interrupted, abruptExit, '/CUT=after'), /action=upgrade\b.*installed=1\.0\.0\.0\b/u);
    assert.match(readFileSync(selector, 'utf8'), /^2\.0\.0\.0-/u);

    // Losing the selector after a switch must not authorize rollback to 1.0.
    unlinkSync(selector);
    assert.match(install(older, preflightRejected), /reason=version_unknown\b/u);
    assert.ok(existsSync(pending));
  } finally {
    if (!existsSync(app)) renameSync(backup, app);
  }
}
