import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { firewallCommand } from '../../../../desktop/install/windows/firewall/command.mjs';
import { fixture, quiet, setupFailed } from './installer-fixture.mjs';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

// Exercise the shared pipe and rule planner without requesting admin rights or
// touching firewall policy. A real writer would never see these fixture files.
const elevate = `
param([string]$RulesScript)
& {
${readFileSync(new URL('elevate.ps1', platform), 'utf8')}
} -RulesScript $RulesScript -StartWriter {
    param($Info)
    if ($Info.Verb -ne 'runas' -or $Info.WindowStyle -ne 'Hidden' -or -not $Info.UseShellExecute) { throw 'Unexpected elevation scope' }
    if ([IO.File]::Exists("$launcher.decline")) {
        throw [Reflection.TargetInvocationException]::new([ComponentModel.Win32Exception]::new(1223))
    }
    $Info.Verb = 'open'
    [Diagnostics.Process]::Start($Info)
}
`;

const rules = `
# Loading NetSecurity for one missing mock would replace the other fake commands.
Import-Module Microsoft.PowerShell.Management, Microsoft.PowerShell.Utility -ErrorAction Stop
$PSModuleAutoLoadingPreference = 'None'
function Get-NetFirewallRule { }
function Remove-NetFirewallRule { throw 'No existing rules' }
function New-NetFirewallRule {
    [CmdletBinding()] param($Name, $DisplayName, $Group, $Program, $Direction, $Action, $Protocol, $Profile, $Enabled, $PolicyStore)
    if ([IO.File]::Exists("$Program.fail")) { throw 'Write failed' }
    [IO.File]::AppendAllText("$Program.rules", "$Protocol $Direction $Action $Profile $Program" + [Environment]::NewLine)
}
` + readFileSync(new URL('rules.ps1', platform), 'utf8');

export function verifyFirewall(t) {
  const { app, build, install, problem, dir, uninstallKey } = fixture(t, { firewall: firewallCommand({ elevate, rules }) });
  const launcher = join(app, 'windshare.exe');
  const selected = '/MERGETASKS=firewall';
  const setup = build('1.0.0.0', 'valid');
  const interactive = (exe, expected = 0, ...args) => install(exe, expected, '/PROBEINTERACTIVE=1', ...args);

  const first = interactive(setup);
  assert.match(first, /event=desktop_firewall_result\b.*outcome=applied\b/u);
  assert.deepEqual(readFileSync(launcher + '.rules', 'utf8').trim().split(/\r?\n/u).sort(),
    ['TCP', 'UDP'].map(protocol => protocol + ' Inbound Allow Any ' + launcher));
  unlinkSync(launcher + '.rules');

  assert.match(interactive(setup), /outcome=skipped reason=unselected/u);
  assert.match(install(setup, 0, selected), /outcome=skipped reason=silent/u);
  // Previous installers have no record of this task in either preference list.
  for (const [field, value] of [['Selected', 'contextmenu'], ['Deselected', 'desktopicon']]) {
    execFileSync('reg.exe', ['add', uninstallKey, '/v', 'Inno Setup: ' + field + ' Tasks', '/d', value, '/f', '/reg:64'], quiet);
  }
  const upgrade = build('2.0.0.0', 'valid');
  assert.match(interactive(upgrade), /action=upgrade\b.*outcome=skipped reason=unselected/u);
  assert.match(interactive(upgrade, 0, '/MERGETASKS=!firewall'), /outcome=skipped reason=unselected/u);
  assert.ok(!existsSync(launcher + '.rules'));

  writeFileSync(launcher + '.decline', '');
  const declined = interactive(upgrade, 0, selected);
  assert.match(declined, /event=desktop_firewall_result\b.*outcome=declined\b.*child_exit=1223/u);
  assert.doesNotMatch(declined, /event=desktop_firewall_warning/u);
  assert.match(declined, /event=desktop_completed\b.*outcome=success exit=0/u);
  unlinkSync(launcher + '.decline');

  writeFileSync(launcher + '.fail', '');
  const failed = interactive(upgrade, 0, selected);
  assert.equal(problem(failed).stage, 'firewall');
  assert.match(failed, /event=desktop_firewall_result\b.*outcome=failed\b.*child_exit=1\b/u);
  assert.match(failed, /event=desktop_completed\b.*outcome=partial exit=0/u);
  unlinkSync(launcher + '.fail');
  const active = dir();
  const invalid = build('3.0.0.0', 'invalid');
  assert.doesNotMatch(interactive(invalid, setupFailed, selected), /event=desktop_firewall_/u);
  assert.equal(dir(), active);
}
