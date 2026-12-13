import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { existsSync, readFileSync, readdirSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { fixture, preflightRejected, quiet, run } from './installer-fixture.mjs';

function buildProbe(root) {
  const script = join(root, 'test.iss');
  const source = readFileSync(script, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=maintenance')
    .replace(/#include "([^"]+lifecycle\.iss)"/u, (_, path) => `
function FailPreparation: Boolean;
begin
  Result := ExpandConstant('{param:CUT|}') = 'prepare';
  if ExpandConstant('{param:CUT|}') = 'foreign' then
  begin
    SaveStringToFile(AddBackslash(SetupRoot) + 'notes.txt', 'mine', False);
    Result := True;
  end;
end;
` + readFileSync(path, 'utf8').replace('not CreateDir(Payload(Candidate))', 'FailPreparation or $&'));
  // Run the real competing process synchronously at a known transaction boundary.
  // The child receives no contender, even if a regression lets it through.
  writeFileSync(script, source + `
procedure RunContender;
var
  Other, Params: String;
  Code: Integer;
begin
  Other := ExpandConstant('{param:OTHER|}');
  if Other = '' then Exit;
  Params := '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART /LOG="' + ExpandConstant('{param:TRACE|}') + '"';
  if not Exec(Other, Params, '', SW_HIDE, ewWaitUntilTerminated, Code) or (Code = 0) then
    RaiseException('Unexpected contender result: ' + IntToStr(Code));
end;

<event('CurStepChanged')>
procedure ProbeInstall(Step: TSetupStep);
begin
  if (Step = ssInstall) and (ExpandConstant('{param:CUT|}') = 'cleaned') then Abort;
  if Step = ssPostInstall then RunContender;
end;

<event('CurUninstallStepChanged')>
procedure ProbeRemove(Step: TUninstallStep);
begin
  if Step = usUninstall then RunContender;
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);
  return join(root, 'maintenance.exe');
}

export function verifyMaintenance(t) {
  const { root, app, build, install, log, attemptKey, selector, uninstall } = fixture(t);
  const setup = build('1.0.0.0', 'good');
  const probe = buildProbe(root);
  const hasAttempt = () => spawnSync('reg.exe', ['query', attemptKey, '/reg:64'], quiet).status === 0;
  const prepareAborted = 3;
  install(probe, prepareAborted, '/CUT=prepare');
  assert.deepEqual(readdirSync(app), []);
  assert.ok(!hasAttempt());

  install(probe, prepareAborted, '/CUT=foreign');
  const notes = join(app, 'notes.txt');
  assert.ok(hasAttempt());
  install(setup, preflightRejected);
  assert.equal(readFileSync(notes, 'utf8'), 'mine');
  unlinkSync(notes);
  assert.match(install(probe, prepareAborted, '/CUT=cleaned'), /event=desktop_attempt_recovered\b/u);
  assert.deepEqual(readdirSync(app), []);
  assert.ok(!hasAttempt());

  const checkBusy = path => {
    const trace = readFileSync(path, 'utf8');
    assert.match(trace, /event=desktop_failed\b.*reason=maintenance_busy\b/u);
    assert.doesNotMatch(trace, /event=desktop_(?:record_recovered|inspected|prepared)\b/u);
  };
  const installing = join(root, 'installing.log');
  const removing = join(root, 'removing.log');
  const repairing = join(root, 'repairing.log');
  install(probe, 0, '/OTHER=' + setup, '/TRACE=' + installing);
  checkBusy(installing);
  const before = readFileSync(selector, 'utf8');
  install(probe, 0, '/OTHER=' + uninstall, '/TRACE=' + removing);
  checkBusy(removing);
  assert.notEqual(readFileSync(selector, 'utf8'), before);
  run(uninstall, ['/OTHER=' + setup, '/TRACE=' + repairing], log);
  checkBusy(repairing);
  assert.ok(!existsSync(selector));
}
