import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { existsSync, readdirSync, readFileSync, renameSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { firewallCommands, firewallExit } from '../../../../desktop/install/windows/firewall/command.mjs';
import { fixture, quiet, run, setupFailed } from './installer-fixture.mjs';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

// Exercise the shared pipe and rule planner without requesting admin rights or
// touching firewall policy. A real writer would never see these fixture files.
const elevate = `
param([string]$PackedWriter, [string]$WriterBindings)
$options = @{}
if ([IO.File]::Exists("$env:TEMP/policy.wait")) { $options.WriterTimeoutMilliseconds = 1 }
& {
${readFileSync(new URL('elevate.ps1', platform), 'utf8')}
} -PackedWriter $PackedWriter -WriterBindings $WriterBindings @options -StartWriter {
    param($Info)
    if ($Info.Verb -ne 'runas' -or $Info.WindowStyle -ne 'Hidden' -or -not $Info.UseShellExecute) { throw 'Unexpected elevation scope' }
    if ([IO.File]::Exists("$env:TEMP/policy.decline")) {
        throw [Reflection.TargetInvocationException]::new([ComponentModel.Win32Exception]::new(1223))
    }
    $Info.Verb = 'open'
    [Diagnostics.Process]::Start($Info)
}
`;

const inbound = `
function Get-ExecutableInboundRule($Path) {
    if (![IO.File]::Exists("$Path.external")) { return }
    foreach ($line in [IO.File]::ReadAllLines("$Path.external")) {
        $protocol, $action = $line -split ' '
        [pscustomobject]@{ Protocol = $protocol; Rule = @{ Action = $action } }
    }
}
`;

// Loading NetSecurity for one missing mock would replace the other fake commands.
const isolated = `
Import-Module Microsoft.PowerShell.Management, Microsoft.PowerShell.Utility -ErrorAction Stop
$PSModuleAutoLoadingPreference = 'None'
`;
const planner = readFileSync(new URL('rules.ps1', platform), 'utf8');
const rules = isolated + `
function Get-NetFirewallRule {
    if (![IO.File]::Exists($store)) { return }
    $entries = [IO.File]::ReadAllLines($store)
    foreach ($plan in $plans) {
        foreach ($entry in $entries) {
            if ($entry.StartsWith($plan.Protocol + ' Inbound ')) {
                [pscustomobject]@{ Name = $plan.Name; Group = $ownedGroup; Protocol = $plan.Protocol; Program = ($entry -split ' ', 5)[4] }
                break
            }
        }
    }
}
function Get-NetFirewallApplicationFilter {
    process { [pscustomobject]@{ Program = $_.Program } }
}
function Remove-NetFirewallRule {
    process {
        [IO.File]::AppendAllText("$env:TEMP/policy.removed", $_.Protocol + [Environment]::NewLine)
        [IO.File]::WriteAllLines($store, [string[]]([IO.File]::ReadAllLines($store) -notlike ($_.Protocol + ' *')))
    }
}
function New-NetFirewallRule {
    [CmdletBinding()] param($Name, $DisplayName, $Group, $Program, $Direction, $Action, $Protocol, $Profile, $Enabled, $PolicyStore)
    if ([IO.File]::Exists("$Program.fail") -and [IO.File]::ReadAllText("$Program.fail") -eq $Protocol) { throw 'Write failed' }
    $entry = "$Protocol $Direction $Action $Profile $Program" + [Environment]::NewLine
    if ([IO.File]::Exists("$env:TEMP/policy.defer")) {
        # The provider accepted the request, but the writer lost its reply.
        [IO.File]::WriteAllText("$store.submitted", $entry)
        exit 1
    }
    [IO.File]::AppendAllText($store, $entry)
}
$store = "$env:TEMP/policy.rules"
` + planner;

export function verifyFirewall(t) {
  const { app, root, build, install, problem, dir, uninstallKey, uninstall, log } =
    fixture(t, { firewall: firewallCommands({ elevate, rules, inbound }) });
  const launcher = join(app, 'windshare.exe');
  const policy = join(root, 'policy.rules');
  const removed = join(root, 'policy.removed');
  const selected = '/MERGETASKS=firewall';
  const setup = build('1.0.0.0', 'valid');
  const interactive = (exe, expected = 0, ...args) => install(exe, expected, '/PROBEINTERACTIVE=1', ...args);

  const invalid = build('3.0.0.0', 'invalid');
  // A failed activation leaves a registered uninstaller, but there has never
  // been a published app for which the user could have approved rules.
  assert.doesNotMatch(interactive(invalid, setupFailed), /event=desktop_firewall_/u);
  const external = launcher + '.external';
  writeFileSync(external, 'Any Allow');
  const allowed = interactive(setup);
  assert.match(allowed, /event=desktop_firewall_result\b.*outcome=preserved_external\b/u);
  assert.doesNotMatch(allowed, /preserved_block=1/u);
  assert.ok(!existsSync(policy));

  function checkPreservedBlock(outcome) {
    const trace = interactive(setup, 0, selected);
    assert.match(trace, new RegExp('event=desktop_firewall_result\\b.*outcome=' + outcome + ' preserved_block=1\\b', 'u'));
    assert.doesNotMatch(trace, /event=desktop_firewall_warning/u);
    assert.match(trace, /event=desktop_completed\b.*outcome=success exit=0/u);
  }
  writeFileSync(external, 'UDP Block\nTCP Block');
  checkPreservedBlock('preserved_external');
  assert.ok(!existsSync(policy));
  writeFileSync(external, 'UDP Block\nUDP Allow');
  checkPreservedBlock('applied');
  checkPreservedBlock('unchanged');
  assert.equal(readFileSync(policy, 'utf8').trim(), 'TCP Inbound Allow Any ' + launcher);
  unlinkSync(external);
  unlinkSync(policy);

  const expectedRules = ['TCP', 'UDP'].map(protocol => protocol + ' Inbound Allow Any ' + launcher);
  const installedRules = () => readFileSync(policy, 'utf8').trim().split(/\r?\n/u).sort();
  const repair = interactive(setup);
  assert.match(repair, /action=repair\b.*intent=add_missing outcome=applied\b/u);
  assert.deepEqual(installedRules(), expectedRules);
  const repeated = interactive(setup);
  assert.match(repeated, /event=desktop_firewall_result\b.*outcome=unchanged\b/u);
  assert.ok(!existsSync(removed));
  unlinkSync(policy);

  assert.match(interactive(setup, 0, '/TASKS=contextmenu'), /outcome=skipped reason=unselected/u);
  assert.match(install(setup, 0, selected), /outcome=skipped reason=silent/u);
  assert.ok(!existsSync(policy));
  // Previous installers have no record of this task in either preference list.
  for (const [field, value] of [['Selected', 'contextmenu'], ['Deselected', 'desktopicon']]) {
    execFileSync('reg.exe', ['add', uninstallKey, '/v', 'Inno Setup: ' + field + ' Tasks', '/d', value, '/f', '/reg:64'], quiet);
  }
  const upgrade = build('2.0.0.0', 'valid');
  writeFileSync(policy, expectedRules[0] + '\r\n');
  assert.match(interactive(upgrade), /action=upgrade\b.*intent=add_missing outcome=applied\b/u);
  assert.deepEqual(installedRules(), expectedRules);
  assert.ok(!existsSync(removed));
  unlinkSync(policy);
  assert.match(interactive(upgrade, 0, '/MERGETASKS=!firewall'), /outcome=skipped reason=unselected/u);
  assert.ok(!existsSync(policy));

  // A previous opt-out must not suppress the default on the next run.
  writeFileSync(join(root, 'policy.decline'), '');
  const declined = interactive(upgrade);
  assert.match(declined, /event=desktop_firewall_result\b.*outcome=declined\b.*child_exit=1223/u);
  assert.doesNotMatch(declined, /event=desktop_firewall_warning/u);
  assert.match(declined, /event=desktop_completed\b.*outcome=success exit=0/u);
  unlinkSync(join(root, 'policy.decline'));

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
  assert.equal(readFileSync(removed, 'utf8').trim(), 'UDP');
  assert.equal(readFileSync(policy, 'utf8'), '');
  assert.ok(!existsSync(launcher));
}

async function waitUntil(done, message) {
  const deadline = Date.now() + quiet.timeout;
  while (!done()) {
    assert.ok(Date.now() < deadline, message);
    await delay(50);
  }
}

export async function verifyFirewallExpiry(t) {
  // Only the old add is stalled. Uninstall must be able to inspect the empty
  // store, and the new launcher at the same path must not revive the old request.
  const gated = `
try {
    if ($RuleAction -eq 'add-missing') {
        while ([IO.File]::Exists("$env:TEMP/policy.wait")) { Start-Sleep -Milliseconds 25 }
    }
${rules}
} finally {
    if ($RuleAction -eq 'add-missing') { [IO.File]::WriteAllText("$env:TEMP/policy.done", [string]$resultCode) }
}
`;
  const { app, root, build, install, problem, uninstall, log } =
    fixture(t, { firewall: firewallCommands({ elevate, rules: gated, inbound }) });
  const setup = build('1.0.0.0', 'valid');
  const launcher = join(app, 'windshare.exe');
  const policy = join(root, 'policy.rules');
  const interactive = '/PROBEINTERACTIVE=1';
  const gate = join(root, 'policy.wait');
  writeFileSync(gate, '');
  try {
    const late = install(setup, 0, interactive);
    assert.equal(problem(late).reason, 'add_missing_unknown');
    assert.match(late, /event=desktop_completed\b.*outcome=partial exit=0/u);
    assert.match(run(uninstall, [interactive, '/PROBEREMOVE=1'], log), /intent=inspect outcome=absent\b/u);
    assert.ok(!existsSync(launcher) && !existsSync(policy));
    await waitUntil(() => !existsSync(app) || !readdirSync(app).length, 'uninstaller still running');
    assert.match(install(setup, 0, interactive, '/MERGETASKS=!firewall'), /outcome=skipped reason=unselected/u);
    assert.ok(existsSync(launcher));
  } finally {
    unlinkSync(gate);
  }
  const done = join(root, 'policy.done');
  await waitUntil(() => existsSync(done) && readFileSync(done, 'utf8').length > 0, 'old writer did not finish');
  assert.equal(readFileSync(done, 'utf8'), String(firewallExit.timeout));
  assert.ok(!existsSync(policy));
}

export async function verifyFirewallRecovery(t) {
  const { app, root, build, install, uninstall, log } =
    fixture(t, { firewall: firewallCommands({ elevate, rules, inbound }) });
  const setup = build('1.0.0.0', 'valid');
  const launcher = join(app, 'windshare.exe');
  const policy = join(root, 'policy.rules');
  const removed = join(root, 'policy.removed');
  const interactive = '/PROBEINTERACTIVE=1';
  const remove = [interactive, '/PROBEREMOVE=1'];
  writeFileSync(join(root, 'policy.defer'), '');
  const late = install(setup, 0, interactive);
  assert.match(late, /intent=add_missing outcome=unknown\b/u);
  assert.ok(!existsSync(policy));
  // Commit only the request submitted before the reply was lost.
  renameSync(policy + '.submitted', policy);

  writeFileSync(join(root, 'policy.decline'), '');
  const declined = run(uninstall, remove, log);
  assert.match(declined, /intent=inspect outcome=present\b/u);
  assert.match(declined, /intent=remove outcome=declined\b/u);
  assert.ok(!existsSync(launcher) && !existsSync(removed));
  unlinkSync(join(root, 'policy.decline'));
  await waitUntil(() => !existsSync(app) || !readdirSync(app).length, 'uninstaller still running');
  const reinstall = install(setup, 0, interactive, '/MERGETASKS=!firewall');
  assert.match(reinstall, /outcome=skipped reason=unselected/u);
  assert.match(run(uninstall, remove, log), /intent=remove outcome=applied\b/u);
  assert.equal(readFileSync(removed, 'utf8').trim(), 'UDP');
  assert.equal(readFileSync(policy, 'utf8'), '');
}

export function verifyFirewallDiscovery() {
  // Only an affirmative, path-verified result may trigger a removal prompt.
  for (const [query, expected] of [
    ['function Get-NetFirewallRule {}', firewallExit.absent],
    ['function Get-NetFirewallRule { throw "Provider unavailable" }', 1],
    [`function Get-NetFirewallRule { $plans[0] }
function Get-NetFirewallApplicationFilter { process { [pscustomobject]@{ Program = 'another.exe' } } }`, 1],
    ['Start-Sleep -Seconds 5', firewallExit.timeout],
  ]) {
    const { inspect } = firewallCommands({
      inbound, rules: isolated + query + '\n' + planner,
      queryTimeoutMilliseconds: expected === firewallExit.timeout ? 50 : 5000,
    });
    const result = spawnSync('powershell.exe', ['-NoProfile', '-NonInteractive', '-EncodedCommand', inspect], quiet);
    assert.equal(result.status, expected, result.stderr?.toString());
  }
}
