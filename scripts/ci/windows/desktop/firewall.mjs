import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { existsSync, readFileSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { firewallCommands } from '../../../../desktop/install/windows/firewall/command.mjs';
import { fixture, quiet, run, setupFailed } from './installer-fixture.mjs';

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

const inbound = `
function Get-ExecutableInboundRule($Path) {
    if ([IO.File]::Exists("$Path.external")) { [pscustomobject]@{ Protocol = 'Any' } }
}
`;

const rules = `
# Loading NetSecurity for one missing mock would replace the other fake commands.
Import-Module Microsoft.PowerShell.Management, Microsoft.PowerShell.Utility -ErrorAction Stop
$PSModuleAutoLoadingPreference = 'None'
function Get-NetFirewallRule {
    if ([IO.File]::Exists("$Executable.rules")) {
        foreach ($plan in $plans) {
            if ([IO.File]::ReadAllText("$Executable.rules").Contains($plan.Protocol + ' Inbound')) {
                [pscustomobject]@{ Name = $plan.Name; Group = $ownedGroup; Protocol = $plan.Protocol }
            }
        }
    }
}
function Get-NetFirewallApplicationFilter {
    process { [pscustomobject]@{ Program = $Executable } }
}
function Remove-NetFirewallRule {
    process { [IO.File]::AppendAllText("$Executable.removed", $_.Protocol + [Environment]::NewLine) }
}
function New-NetFirewallRule {
    [CmdletBinding()] param($Name, $DisplayName, $Group, $Program, $Direction, $Action, $Protocol, $Profile, $Enabled, $PolicyStore)
    if ([IO.File]::Exists("$Program.fail") -and [IO.File]::ReadAllText("$Program.fail") -eq $Protocol) { throw 'Write failed' }
    [IO.File]::AppendAllText("$Program.rules", "$Protocol $Direction $Action $Profile $Program" + [Environment]::NewLine)
}
` + readFileSync(new URL('rules.ps1', platform), 'utf8');

export function verifyFirewall(t) {
  const { app, build, install, problem, dir, uninstallKey, firewallKey, uninstall, log } =
    fixture(t, { firewall: firewallCommands({ elevate, rules, inbound }) });
  const launcher = join(app, 'windshare.exe');
  const selected = '/MERGETASKS=firewall';
  const setup = build('1.0.0.0', 'valid');
  const interactive = (exe, expected = 0, ...args) => install(exe, expected, '/PROBEINTERACTIVE=1', ...args);

  const invalid = build('3.0.0.0', 'invalid');
  // A failed activation leaves a registered uninstaller, but there has never
  // been a published app for which the user could have approved rules.
  assert.doesNotMatch(interactive(invalid, setupFailed), /event=desktop_firewall_/u);
  writeFileSync(launcher + '.external', '');
  assert.match(interactive(setup), /event=desktop_firewall_result\b.*outcome=preserved_external\b/u);
  assert.ok(!existsSync(launcher + '.rules'));
  assert.equal(spawnSync('reg.exe', ['query', firewallKey, '/reg:64'], quiet).status, 1);
  unlinkSync(launcher + '.external');

  const first = interactive(setup, 0, selected);
  assert.match(first, /event=desktop_firewall_result\b.*outcome=applied\b/u);
  assert.deepEqual(readFileSync(launcher + '.rules', 'utf8').trim().split(/\r?\n/u).sort(),
    ['TCP', 'UDP'].map(protocol => protocol + ' Inbound Allow Any ' + launcher));
  const repeated = interactive(setup, 0, selected);
  assert.match(repeated, /event=desktop_firewall_result\b.*outcome=unchanged\b/u);
  assert.ok(!existsSync(launcher + '.removed'));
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

  writeFileSync(launcher + '.fail', 'UDP');
  const failed = interactive(upgrade, 0, selected);
  assert.equal(problem(failed).stage, 'firewall');
  assert.match(failed, /event=desktop_firewall_result\b.*outcome=failed\b.*child_exit=1\b/u);
  assert.match(failed, /event=desktop_completed\b.*outcome=partial exit=0/u);
  writeFileSync(launcher + '.fail', 'TCP');
  const partial = interactive(upgrade, 0, selected);
  assert.match(partial, /event=desktop_firewall_result\b.*outcome=partial\b/u);
  assert.match(partial, /event=desktop_completed\b.*outcome=partial exit=0/u);
  unlinkSync(launcher + '.fail');
  const active = dir();
  assert.doesNotMatch(interactive(invalid, setupFailed, selected), /event=desktop_firewall_/u);
  assert.equal(dir(), active);

  const removal = run(uninstall, ['/PROBEINTERACTIVE=1', '/PROBEREMOVE=1'], log);
  assert.match(removal, /event=desktop_firewall_result\b.*intent=remove outcome=applied\b/u);
  assert.equal(readFileSync(launcher + '.removed', 'utf8').trim(), 'UDP');
  assert.equal(spawnSync('reg.exe', ['query', firewallKey, '/reg:64'], quiet).status, 1);
  assert.ok(!existsSync(launcher));
}
