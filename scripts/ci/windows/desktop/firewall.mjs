import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { firewallCommand } from '../../../../desktop/install/windows/firewall/command.mjs';
import { fixture, quiet, setupFailed } from './installer-fixture.mjs';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

// Exercise the shared pipe and rule planner without requesting admin rights or
// touching firewall policy. A real writer would never see these fixture files.
const elevate = String.raw`
function Start-Process {
    param($FilePath, $Verb, $WindowStyle, [switch]$PassThru, $ArgumentList)
    if ($Verb -ne 'RunAs' -or $WindowStyle -ne 'Hidden') { throw 'Unexpected elevation scope' }
    if ([IO.File]::Exists("$launcher.decline")) { throw [ComponentModel.Win32Exception]::new(1223) }
    Microsoft.PowerShell.Management\Start-Process -FilePath $FilePath -WindowStyle Hidden -PassThru -ArgumentList $ArgumentList
}
` + readFileSync(new URL('elevate.ps1', platform), 'utf8');

const rules = `
function Get-NetFirewallRule { }
function Remove-NetFirewallRule { throw 'No existing rules' }
function New-NetFirewallRule {
    [CmdletBinding()] param($Name, $DisplayName, $Group, $Program, $Direction, $Action, $Protocol, $Profile, $Enabled, $PolicyStore)
    if ([IO.File]::Exists("$Program.fail")) { throw 'Write failed' }
    [IO.File]::AppendAllText("$Program.rules", "$Protocol $Direction $Action $Profile $Program" + [Environment]::NewLine)
}
` + readFileSync(new URL('rules.ps1', platform), 'utf8');

function interactiveProbe(root) {
  // Keep Inno headless while exercising its actual task selection and publication.
  const path = join(root, 'test.iss');
  const source = readFileSync(path, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=interactive')
    .replace(/#include "([^"]+lifecycle\.iss)"/u, (_, file) => readFileSync(file, 'utf8')
      .replace('ConfigureFirewall(WizardSilent(),', 'ConfigureFirewall(False,'));
  writeFileSync(path, source);
  execFileSync(findInnoCompiler(), ['/Q', path], quiet);
  return join(root, 'interactive.exe');
}

export function verifyFirewall(t) {
  const { root, app, build, install, problem, dir } = fixture(t, { firewall: firewallCommand({ elevate, rules }) });
  const launcher = join(app, 'windshare.exe');
  const selected = '/MERGETASKS=firewall';
  const unattended = build('1.0.0.0', 'valid');
  const interactive = interactiveProbe(root);

  const first = install(interactive);
  assert.match(first, /event=desktop_firewall_result\b.*outcome=applied\b/u);
  assert.deepEqual(readFileSync(launcher + '.rules', 'utf8').trim().split(/\r?\n/u).sort(),
    ['TCP', 'UDP'].map(protocol => protocol + ' Inbound Allow Any ' + launcher));
  unlinkSync(launcher + '.rules');

  assert.match(install(interactive), /outcome=skipped reason=unselected/u);
  assert.match(install(unattended, 0, selected), /outcome=skipped reason=silent/u);
  assert.match(install(interactive, 0, '/MERGETASKS=!firewall'), /outcome=skipped reason=unselected/u);
  assert.ok(!existsSync(launcher + '.rules'));

  writeFileSync(launcher + '.decline', '');
  const declined = install(interactive, 0, selected);
  assert.match(declined, /event=desktop_firewall_result\b.*outcome=declined\b.*child_exit=1223/u);
  unlinkSync(launcher + '.decline');

  writeFileSync(launcher + '.fail', '');
  const failed = install(interactive, 0, selected);
  assert.equal(problem(failed).stage, 'firewall');
  assert.match(failed, /event=desktop_firewall_result\b.*outcome=failed\b.*child_exit=1\b/u);
  assert.match(failed, /event=desktop_completed\b.*outcome=partial exit=0/u);
  unlinkSync(launcher + '.fail');
  const active = dir();
  build('2.0.0.0', 'invalid');
  assert.doesNotMatch(install(interactiveProbe(root), setupFailed, selected), /event=desktop_firewall_/u);
  assert.equal(dir(), active);
}
