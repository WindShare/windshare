import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import {
  existsSync, mkdirSync, readFileSync, readdirSync, renameSync, rmdirSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { join } from 'node:path';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { fixture, preflightRejected, quiet, run } from './installer-fixture.mjs';

const abruptExit = 89;
const replace = '/REPLACEUNAVAILABLE=1';

function buildRebuildProbe(root) {
  const script = join(root, 'test.iss');
  // Exercise the real handle lookup after rename and during recovery, without relying on filesystem timing.
  const probe = String.raw`
function ProbePath(const Dir: String): String;
begin
  Result := Dir;
  if Dir <> ExpandConstant('{param:DIR|}') then Exit;
  if ExpandConstant('{param:CUT|}') = 'lookup' then
    Result := ExpandConstant('{src}\absent')
  else if ExpandConstant('{param:CUT|}') = 'swap' then
  begin
    if not MoveFileExW(Dir, ExpandConstant('{src}\parked'), MOVE_WRITE_THROUGH) then RaiseException('move failed');
    if not CreateDir(Dir) then RaiseException('replacement failed');
  end;
end;
`;
  const source = readFileSync(script, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=interrupted')
    .replace(/#include "([^"]+rebuild\.iss)"/u, (_, path) => probe + readFileSync(path, 'utf8')
      .replace('Handle := CreateFileW(Dir,', 'Handle := CreateFileW(ProbePath(Dir),'))
    .replace(/#include "([^"]+lifecycle\.iss)"/u, (_, path) =>
      "procedure ExitFixture(Code: LongWord); external 'ExitProcess@kernel32.dll stdcall';\n" +
      "procedure InterruptAt(Point: String);\nbegin\n" +
      "  if ExpandConstant('{param:CUT|}') = Point then ExitFixture(" + abruptExit + ");\nend;\n" +
      readFileSync(path, 'utf8')
        .replace('Result := CreateDir(Versions);', "$& InterruptAt('versions');")
        .replace('Phase := spExtracting;', "$& InterruptAt('pending');"))
    .replace('BeforeInstall: BeginExtractFile; AfterInstall: EndExtractFile',
      'BeforeInstall: BeforeReceipt; AfterInstall: AfterReceipt');
  writeFileSync(script, source + `
procedure BeforeReceipt;
begin
  InterruptAt('before');
  BeginExtractFile;
  if ExpandConstant('{param:CUT|}') = 'rollback' then CreateDir(AddBackslash(SetupRoot) + 'LICENSE');
end;
procedure AfterReceipt;
begin
  EndExtractFile;
  InterruptAt('after');
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);
  return join(root, 'interrupted.exe');
}

function setPublished(uninstallKey, value) {
  execFileSync('reg.exe',
    ['add', uninstallKey, '/v', 'WindSharePublishedGeneration', '/d', value, '/f', '/reg:64'], quiet);
}

export function verifyRebuildRelocation(t) {
  const {
    root, build, install, log, uninstallKey, assertDesktopTask, assertMenuRegistered,
    verifyLinks, startShortcut, desktopShortcut,
  } = fixture(t);
  const older = build('1.0.0.0', 'older');
  const setup = build('2.0.0.0', 'current');
  const crash = buildRebuildProbe(root);
  const original = join(root, 'original');
  const inPlace = '/DIR=' + original;
  run(setup, [inPlace, '/MERGETASKS=desktopicon'], log);
  const history = readFileSync(join(original, 'windshare-active'), 'utf8');
  const backup = join(root, 'backup');
  renameSync(original, backup);
  run(crash, [inPlace, replace, '/CUT=after'], log, abruptExit);

  // Even with desktop.id extracted, a changed registration cannot turn a downgrade into a first install.
  setPublished(uninstallKey, 'unpublished');
  try {
    assert.match(install(older, preflightRejected, replace), /reason=registration_changed\b/u);
  } finally { setPublished(uninstallKey, history); }

  const foreign = join(original, 'notes.txt');
  writeFileSync(foreign, 'mine');
  const originalFiles = () => readdirSync(original, { recursive: true }).sort();
  const before = originalFiles();
  assert.match(run(setup, [inPlace, replace], log, preflightRejected), /reason=unexpected_file\b/u);
  install(setup, preflightRejected);
  run(setup, ['/DIR=' + backup, replace], log, preflightRejected);
  assert.match(install(older, preflightRejected, replace), /reason=downgrade\b/u);
  assert.match(install(setup, 0, replace), /event=desktop_completed\b.*action=repair\b/u);
  assert.deepEqual(originalFiles(), before);
  assert.equal(readFileSync(foreign, 'utf8'), 'mine');
  assertDesktopTask(true);
  assertMenuRegistered();
  verifyLinks(startShortcut, desktopShortcut);
}

export async function verifyInterruptedRebuild(t) {
  const {
    app, root, build, install, log, pending, selector, uninstall, uninstallKey, attemptKey,
    assertDesktopTask, assertMenuRegistered, problem,
  } = fixture(t);
  const older = build('1.0.0.0', 'older');
  const setup = build('2.0.0.0', 'current');
  const crash = buildRebuildProbe(root);

  install(setup, 0, '/MERGETASKS=desktopicon');
  const history = readFileSync(selector, 'utf8');
  const backup = join(root, 'original');
  renameSync(app, backup);
  try {
    const interrupt = point => install(crash, abruptExit, replace, '/CUT=' + point);
    const prepareAborted = 3;
    const mismatch = problem(install(crash, prepareAborted, replace, '/CUT=swap'));
    assert.equal(mismatch.reason, 'identity_mismatch');
    assert.equal(mismatch.step, 'directory_identity');
    assert.equal(mismatch.win32, undefined);
    assert.deepEqual(readdirSync(app), []);
    const parked = join(root, 'parked');
    assert.match(install(setup, preflightRejected, replace), /ownership=unverified\b/u);
    renameSync(app, join(root, 'replacement'));
    renameSync(parked, app);
    assert.match(install(setup, preflightRejected), /ownership=rebuild_interrupted\b/u);
    renameSync(app, parked);

    const unavailable = problem(install(crash, prepareAborted, replace, '/CUT=lookup'));
    assert.equal(unavailable.reason, 'identity_unavailable');
    assert.equal(unavailable.step, 'open_directory');
    assert.equal(unavailable.win32, '2'); // ERROR_FILE_NOT_FOUND
    assert.deepEqual(readdirSync(app), []);
    assert.match(interrupt('versions'), /event=desktop_attempt_recovered\b/u);
    assert.deepEqual(readdirSync(app), ['versions']);
    install(setup, preflightRejected);
    run(setup, [replace], log, preflightRejected);
    assert.match(install(older, preflightRejected, replace), /reason=downgrade\b/u);

    // A replacement directory with the same layout is not the one Setup created.
    const moved = join(root, 'moved');
    renameSync(app, moved);
    try {
      mkdirSync(join(app, 'versions'), { recursive: true });
      install(setup, preflightRejected, replace);
      rmdirSync(join(app, 'versions'));
      rmdirSync(app);
    } finally { renameSync(moved, app); }

    assert.match(interrupt('pending'), /event=desktop_attempt_recovered\b/u);
    const snapshot = readFileSync(pending, 'utf8');
    assert.ok(snapshot.includes(history));
    writeFileSync(pending, snapshot.replace(history, 'unpublished'));
    install(setup, preflightRejected, replace);
    writeFileSync(pending, snapshot);
    setPublished(uninstallKey, 'unpublished');
    try { install(setup, preflightRejected, replace); } finally { setPublished(uninstallKey, history); }
    assert.equal(readFileSync(pending, 'utf8'), snapshot);

    // A normal Inno abort runs rollback and DeinitializeSetup, unlike ExitProcess.
    const extractionFailed = 5;
    install(crash, extractionFailed, replace, '/CUT=rollback');
    rmdirSync(join(app, 'LICENSE'));
    interrupt('before');
    assert.ok(existsSync(uninstall));
    assert.ok(!existsSync(join(app, 'desktop.id')));
    interrupt('after');
    assert.ok(existsSync(join(app, 'desktop.id')));
    // A partial receipt cannot authorize an upgrade while the rebuild identity is unreadable.
    assert.match(install(crash, preflightRejected, replace, '/CUT=lookup'), /ownership=unavailable\b/u);
    const foreign = join(app, 'notes.txt');
    writeFileSync(foreign, 'mine');
    install(setup, preflightRejected, replace);
    assert.equal(readFileSync(foreign, 'utf8'), 'mine');
    unlinkSync(foreign);
    assert.match(install(setup, 0, replace), /event=desktop_completed\b.*action=repair\b/u);
    assertDesktopTask(true);
    assertMenuRegistered();
    assert.ok(!existsSync(join(app, 'unins001.exe')));
    assert.ok(existsSync(join(backup, 'windshare.exe')));
    assert.equal(spawnSync('reg.exe', ['query', attemptKey, '/reg:64'], quiet).status, 1);
    run(uninstall, [], log);
    const deadline = Date.now() + quiet.timeout;
    while (existsSync(uninstall) && Date.now() < deadline) await new Promise(resolve => setTimeout(resolve, 100));
    assert.match(install(setup), /action=install\b/u);
  } finally {
    if (!existsSync(app)) renameSync(backup, app);
  }
}
