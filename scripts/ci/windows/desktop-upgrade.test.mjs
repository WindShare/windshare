import assert from 'node:assert/strict';
import { execFileSync, spawn, spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { once } from 'node:events';
import {
  appendFileSync, chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync,
  readdirSync, renameSync, rmdirSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { rm } from 'node:fs/promises';
import { release, tmpdir } from 'node:os';
import { basename, dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { findInnoCompiler } from '../../../desktop/install/windows/build-installer.mjs';
import { renderInnoScript } from '../../../desktop/install/windows/inno.mjs';
import { packagedAppUserModelId } from '../../../desktop/install/windows/metadata.mjs';
import { resolveWindowsPackagingPlan } from '../../../desktop/install/windows/plan.mjs';

const quiet = { windowsHide: true, timeout: 30_000 };
const setupFailed = 20;
const rollbackFailed = 21;
const preflightRejected = 7;
const uninstallAborted = 1;
const silent = ['/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART'];

function run(exe, args, log, expected = 0) {
  const result = spawnSync(exe, [...silent, ...args, '/LOG=' + log], {
    ...quiet, env: { ...process.env, TEMP: dirname(log), TMP: dirname(log) },
  });
  if (result.error) throw result.error;
  const trace = readFileSync(log, 'utf8');
  assert.equal(result.status, expected, trace.slice(-2500));
  return trace;
}

function operation(trace) {
  const ids = new Set(Array.from(trace.matchAll(/\boperation=([\w-]+)/gu), match => match[1]));
  assert.equal(ids.size, 1);
  return [...ids][0];
}

function assertLaunchers(app, appUserModelId, shortcuts) {
  const launcher = join(app, 'windshare.exe');
  assert.ok(existsSync(launcher));
  for (const file of shortcuts) assert.ok(existsSync(file), file);
  execFileSync('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $ErrorActionPreference = 'Stop'
    $shell = New-Object -ComObject WScript.Shell
    $explorer = New-Object -ComObject Shell.Application
    foreach ($file in ($env:TEST_LINKS | ConvertFrom-Json)) {
      $item = $explorer.NameSpace((Split-Path -Parent $file)).ParseName((Split-Path -Leaf $file))
      $id = $item.ExtendedProperty('System.AppUserModel.ID')
      if ($id -cne $env:TEST_AUMID) { throw "Unexpected taskbar ID '$id' for $file" }
      $link = $shell.CreateShortcut($file)
      if ($link.TargetPath -ne $env:TEST_LAUNCHER -or $link.Arguments) {
        throw "Unexpected command in $file -> $($link.TargetPath) $($link.Arguments)"
      }
    }
  `], {
    ...quiet,
    env: { ...process.env, TEST_LINKS: JSON.stringify(shortcuts), TEST_LAUNCHER: launcher, TEST_AUMID: appUserModelId },
  });
}

function stageProbe(staging, identity, clsid) {
  mkdirSync(staging);
  mkdirSync(join(staging, 'identity'));
  mkdirSync(join(staging, 'THIRD_PARTY_LICENSES'));
  writeFileSync(join(staging, 'identity', 'desktop.id'), identity);
  for (const file of ['LICENSE', 'NOTICE', 'README.txt', 'windshare.ico', 'THIRD_PARTY_LICENSES/example']) {
    writeFileSync(join(staging, file), 'fixture');
  }

  // Stand in for native diagnostics so installer recovery can run without a desktop build.
  const probe = join(staging, 'probe.cs');
  writeFileSync(probe, `
    using System.IO;
    class Probe {
      static int Main(string[] args) {
        if (args.Length == 2 && args[0] == "--shell-check" && args[1] == "${clsid}") {
          const int BadExeFormat = 193;
          return File.ReadAllText("windshare_shell.dll") == "broken-shell" ? BadExeFormat : 0;
        }
        if (args.Length == 2 && args[0] == "--shortcut-identity") {
          const int NoPackage = 15700, Timeout = 1460;
          if (!File.Exists("probe-identity")) return Timeout;
          var identity = File.ReadAllText("probe-identity");
          File.Delete("probe-identity");
          if (identity == "unpackaged") return NoPackage;
          return identity == args[1] ? 0 : Timeout;
        }
        if (args.Length != 1 || args[0] != "--host-check") return 1;
        var content = File.ReadAllText("windshare_host.dll");
        if (content == "invalid" || content == "old") {
          File.Copy("../../windshare-pending", "../../interrupted-install", true);
        }
        if (content == "missing-shell") File.Delete("windshare_shell.dll");
        return content == "invalid" ? 7 : 0;
      }
    }`);
  execFileSync(join(process.env.SystemRoot, 'Microsoft.NET/Framework64/v4.0.30319/csc.exe'),
    ['/nologo', '/target:winexe', '/out:' + join(staging, 'windshare.exe'), probe], quiet);
}

function fixture(t, { nativeArchitecture = process.arch } = {}) {
  const compiler = findInnoCompiler();
  assert.ok(compiler);
  const root = mkdtempSync(join(process.env.LOCALAPPDATA, 'Temp', 'windshare-test-'));
  const staging = join(root, 'stage');
  const identity = randomUUID();
  const name = 'WindShareTest-' + identity;
  const clsid = randomUUID();
  // Setup runs on the test machine. The simulated native processor and packaged
  // DLL architecture still drive the real Explorer eligibility and recovery logic.
  const environment = {
    setupArchitecture: process.arch,
    nativeArchitecture,
    classesKey: 'Software\\' + name,
    programs: join(root, 'Start Menu'),
    desktop: join(root, 'Desktop'),
  };
  const registry = 'HKCU\\' + environment.classesKey;
  const shortcutKey = registry + '.Shortcuts';
  const attemptKey = registry + '.Setup';
  const uninstallKey = 'HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + identity + '}_is1';
  const serverKey = registry + '\\CLSID\\{' + clsid + '}\\InprocServer32';
  const verbKey = registry + '\\AllFilesystemObjects\\shell\\' + name;
  const startShortcut = join(environment.programs, name + '.lnk');
  const desktopShortcut = join(environment.desktop, name + '.lnk');
  // Keep renamed installations on the same volume even when TEMP is redirected.
  const app = mkdtempSync(join(dirname(root), 'WindShare Desktop '));
  const log = join(root, 'install.log');
  const uninstall = join(app, 'unins000.exe');
  const selector = join(app, 'windshare-active');
  const profile = join(root, 'LocalAppData');
  const desktopData = join(profile, 'windshare', 'desktop');
  const state = join(desktopData, 'release', 'supershare');
  const personal = join(desktopData, 'development', 'supershare', 'backup', 'notes.txt');
  mkdirSync(dirname(state), { recursive: true });
  mkdirSync(dirname(personal), { recursive: true });
  writeFileSync(personal, 'mine');
  const dir = () => join(app, 'versions', readFileSync(selector, 'utf8'));
  const install = (exe, expected = 0, ...extra) => run(exe, ['/DIR=' + app, ...extra], log, expected);
  const diagnostic = join(root, name + '-last-failure.log');
  const pending = join(app, 'windshare-pending');

  function problem(trace) {
    const summary = readFileSync(diagnostic, 'utf8').trim();
    assert.equal(operation(summary), operation(trace));
    assert.ok(trace.includes(summary));
    assert.ok(!summary.includes(root) && !summary.includes(app));
    return Object.fromEntries(summary.split(' ').map(field => field.split('=')));
  }

  function assertDesktopTask(selected) {
    const field = selected ? 'Inno Setup: Selected Tasks' : 'Inno Setup: Deselected Tasks';
    const tasks = execFileSync('reg.exe', ['query', uninstallKey, '/v', field, '/reg:64'], quiet);
    assert.match(tasks.toString(), /\bdesktopicon\b/u);
  }

  function assertMenuRegistered(payload = dir()) {
    assert.ok(payload.endsWith('-classic'));
    const server = execFileSync('reg.exe', ['query', serverKey, '/ve', '/reg:64'], quiet);
    assert.ok(server.toString().includes(join(payload, 'windshare_shell.dll')), server.toString());
    const handler = execFileSync('reg.exe', ['query', verbKey, '/v', 'ExplorerCommandHandler', '/reg:64'], quiet);
    assert.ok(handler.toString().includes('{' + clsid + '}'), handler.toString());
  }

  function assertMenuUnregistered() {
    for (const key of [serverKey, verbKey]) {
      assert.equal(spawnSync('reg.exe', ['query', key, '/reg:64'], quiet).status, 1, key);
    }
  }

  t.after(async () => {
    try {
      if (existsSync(uninstall) && existsSync(join(app, 'desktop.id')) &&
          spawnSync('reg.exe', ['query', uninstallKey, '/reg:64'], quiet).status === 0) run(uninstall, [], log);
      assert.equal(readFileSync(personal, 'utf8'), 'mine');
      for (const file of [startShortcut, desktopShortcut]) {
        assert.equal(existsSync(file), false, file);
      }
      assertMenuUnregistered();
      assert.equal(spawnSync('reg.exe', ['query', shortcutKey, '/reg:64'], quiet).status, 1);
    } finally {
      for (const key of [registry, shortcutKey, attemptKey]) spawnSync('reg.exe', ['delete', key, '/f', '/reg:64'], quiet);
      // The uninstaller's temporary child finishes deleting its own log after the parent exits.
      await Promise.all([app, root].map(path =>
        rm(path, { recursive: true, force: true, maxRetries: 15, retryDelay: 100 })));
    }
  });
  stageProbe(staging, identity, clsid);

  function build(version, content, { channel = 'release', registrationMode = 'classic', architecture = process.arch } = {}) {
    if (registrationMode === 'sparse-msix') {
      mkdirSync(join(staging, 'Assets'));
      for (const file of ['resources.pri', 'identity/identity.json', 'identity/AppxManifest.xml',
        'register-identity.ps1', 'Assets/logo-44.png']) writeFileSync(join(staging, file), 'fixture');
      writeFileSync(join(staging, 'resources.resfiles'), '\uFEFFAssets\\logo-44.png\r\n');
    }
    const plan = resolveWindowsPackagingPlan({ channel, registrationMode, packageVersion: version });
    const { config } = plan.forTarget(architecture);
    const outputBaseName = 'setup-' + content + '-' + channel;
    const probe = join(staging, 'windshare-probe.exe');
    if (content === 'invalid-probe') writeFileSync(probe, 'broken');
    else copyFileSync(join(staging, 'windshare.exe'), probe);
    for (const file of ['windshare_desktop.dll', 'windshare_host.dll', 'windshare_shell.dll']) writeFileSync(join(staging, file), content);
    const script = renderInnoScript({
      config: {
        ...config, innoAppId: identity, clsid, name, displayName: name, verbKey: name,
        installSubdir: name,
      },
      environment, displayVersion: plan.displayVersion, stagingDir: staging, outputDir: root, outputBaseName, compression: 'none',
    });
    const path = join(root, 'test.iss');
    // /DIR isolates only the binaries. A reintroduced profile deletion must hit the fixture.
    writeFileSync(path, '\uFEFF' + script.replaceAll('{localappdata}', () => profile));
    execFileSync(compiler, ['/Q', path], quiet);
    return join(root, outputBaseName + '.exe');
  }

  return {
    root, app, build, dir, problem, identity, name, install, log, pending, selector, serverKey, state, uninstall,
    attemptKey, uninstallKey, assertDesktopTask,
    startShortcut, desktopShortcut, assertMenuRegistered, assertMenuUnregistered, verbKey,
    verifyLinks: (...paths) => assertLaunchers(app, name, paths),
  };
}

test('Setup accepts the same generation names as the launcher', { skip: process.platform !== 'win32' }, t => {
  const root = mkdtempSync(join(tmpdir(), 'windshare-generations-'));
  t.after(() => rm(root, { recursive: true, force: true, maxRetries: 5 }));
  const contract = fileURLToPath(new URL('../../../desktop/install/windows/contract/', import.meta.url));
  const { generations } = JSON.parse(readFileSync(join(contract, 'vectors.json'), 'utf8'));
  const checks = generations.map(([name, valid]) =>
    `  if ValidGeneration('${name.replaceAll("'", "''")}') <> ${valid} then begin Log('case ${name}'); Exit; end;`);
  const source = join(root, 'generations.iss');
  writeFileSync(source, `\uFEFF[Setup]
AppName=WindShare Generation Contract
AppVersion=1
PrivilegesRequired=lowest
Uninstallable=no
CreateAppDir=no
OutputDir=${root}
OutputBaseFilename=generations
[Code]
#include "${join(contract, 'generation.iss')}"
function InitializeSetup: Boolean;
begin
  Result := False;
${checks.join('\n')}
  Result := True;
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', source], quiet);
  run(join(root, 'generations.exe'), [], join(root, 'contract.log'));
});

test('Arm64 Windows keeps Classic registration native and remembers explicit choices across emulated installs', {
  skip: process.platform !== 'win32',
}, t => {
  const { app, build, dir, install, log, selector, assertMenuRegistered, assertMenuUnregistered } =
    fixture(t, { nativeArchitecture: 'arm64' });
  const x64 = build('1.0.0.0', 'emulated', { architecture: 'x64' });
  const arm64 = build('1.0.0.0', 'native', { architecture: 'arm64' });

  function verifyNoMenu() {
    assert.ok(existsSync(join(app, 'windshare.exe')));
    assert.ok(dir().endsWith('-none'));
    assertMenuUnregistered();
  }

  install(x64, 0, '/TASKS=contextmenu');
  verifyNoMenu();
  assert.match(readFileSync(log, 'utf8'), /reason=architecture_mismatch shell=x64 os=arm64/u);
  install(arm64);
  assertMenuRegistered();

  // A failed switch must restore the native generation even from an x64 installer.
  chmodSync(selector, 0o444);
  try { install(x64, setupFailed); } finally { chmodSync(selector, 0o666); }
  assertMenuRegistered();
  const native = dir();
  const emulated = install(x64, 0, '/MERGETASKS=contextmenu');
  assert.match(emulated, /event=desktop_integration_result\b.*outcome=unsupported\b/u);
  assert.ok(dir().endsWith('-none'));
  assertMenuRegistered(native);
  assert.ok(existsSync(join(native, 'windshare_shell.dll')));

  // A failed receipt deletion must not reinstate an explicitly removed verb.
  const receipt = join(app, 'windshare-integration');
  chmodSync(receipt, 0o444);
  try {
    const partial = install(arm64, 0, '/MERGETASKS=!contextmenu');
    assert.match(partial, /event=desktop_completed\b.*outcome=partial\b/u);
    verifyNoMenu();
  } finally { chmodSync(receipt, 0o666); }
  const disabled = install(arm64);
  assert.match(disabled, /event=desktop_integration_result\b.*outcome=disabled\b/u);
  verifyNoMenu();
  assert.ok(!existsSync(native));
  install(x64, 0, '/MERGETASKS=desktopicon');
  install(arm64);
  verifyNoMenu();
});

test('a missing Explorer icon blocks neither publication nor the share command', {
  skip: process.platform !== 'win32',
}, t => {
  const { root, build, dir, install, assertMenuRegistered, assertMenuUnregistered } = fixture(t);
  const setup = build('1.0.0.0', 'valid');
  const script = join(root, 'test.iss');
  // Lose the icon after extraction but before verification. The host probe runs too late.
  appendFileSync(script, String.raw`
<event('CurStepChanged')>
procedure RemoveExplorerIcon(Step: TSetupStep);
begin
  if Step = ssPostInstall then
    DeleteFile(Payload(Candidate) + '\windshare.ico');
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);

  install(setup, 0, '/MERGETASKS=!contextmenu');
  assert.ok(!existsSync(join(dir(), 'windshare.ico')));
  assertMenuUnregistered();

  const repair = install(setup, 0, '/MERGETASKS=contextmenu');
  assert.doesNotMatch(repair, /event=desktop_payload_incomplete\b/u);
  assert.match(repair, /event=desktop_shell_icon_missing\b/u);
  assert.match(repair, /event=desktop_completed\b.*outcome=success\b/u);
  assert.ok(!existsSync(join(dir(), 'windshare.ico')));
  assertMenuRegistered();
});

test('a broken Explorer DLL keeps the previous command and still publishes the new app', {
  skip: process.platform !== 'win32',
}, t => {
  const { app, build, dir, install, problem, assertMenuRegistered, assertMenuUnregistered } = fixture(t);
  const receipt = join(app, 'windshare-integration');

  function installBrokenCommand(version, recovery) {
    const trace = install(build(version, 'broken-shell'), 0, '/MERGETASKS=contextmenu');
    const warning = problem(trace);
    assert.equal(warning.reason, 'verification_failed');
    assert.equal(warning.recovery, recovery);
    assert.equal(warning.step, 'shell_check');
    assert.equal(warning.child_exit, '193');
    assert.match(trace, /event=desktop_completed\b.*outcome=partial\b/u);
    assert.equal(readFileSync(join(dir(), 'windshare_shell.dll'), 'utf8'), 'broken-shell');
  }

  installBrokenCommand('1.0.0.0', 'not_needed');
  assertMenuUnregistered();
  assert.ok(!existsSync(receipt));
  install(build('1.0.0.0', 'valid'));
  const previous = dir();
  assertMenuRegistered(previous);

  installBrokenCommand('1.1.0.0', 'restored');
  assert.notEqual(dir(), previous);
  assert.equal(readFileSync(receipt, 'utf8'), basename(previous));
  assert.ok(existsSync(join(previous, 'windshare_shell.dll')));
  assertMenuRegistered(previous);

  install(build('1.1.0.0', 'valid'));
  assertMenuRegistered();
  assert.ok(!existsSync(previous));
});

const windows11Build = 22000;
test('restored integration uses the launcher identity and preserves working links on probe failure', {
  skip: process.platform !== 'win32' || Number(release().split('.')[2]) < windows11Build,
}, t => {
  const { app, name, build, install, startShortcut, desktopShortcut, verifyLinks } = fixture(t);
  const links = [startShortcut, desktopShortcut];
  const sparse = { channel: 'development', registrationMode: 'sparse-msix' };
  const { config } = resolveWindowsPackagingPlan(sparse).forTarget(process.arch);
  const packaged = packagedAppUserModelId({ ...config, name });

  // Keep the provider in the private registry. Simulate Windows' independent
  // process identity decision without requiring developer mode or a real package.
  install(build('1.0.0.0', 'valid'), 0, '/MERGETASKS=contextmenu,desktopicon');
  const upgrade = build('2.0.0.0', 'broken-shell', sparse);
  const response = join(app, 'probe-identity');
  function restore(identity) {
    writeFileSync(response, identity);
    const trace = install(upgrade);
    assert.match(trace, /event=desktop_integration_result\b.*outcome=restored\b/u);
    assert.ok(!existsSync(response));
    return trace;
  }

  restore(packaged);
  assertLaunchers(app, packaged, links);
  const original = links.map(path => readFileSync(path));
  assert.match(restore('timeout'), /event=desktop_shortcut_identity_unknown\b.*child_exit=1460\b/u);
  assert.deepEqual(links.map(path => readFileSync(path)), original);
  restore('unpackaged');
  verifyLinks(...links);
});

test('optional registration failure keeps the app launchable and preserves the last working provider', {
  skip: process.platform !== 'win32',
}, t => {
  const {
    app, root, build, install, log, pending, problem, selector, serverKey, startShortcut, desktopShortcut,
    assertMenuRegistered, assertMenuUnregistered, verbKey,
  } = fixture(t);
  // A persistent verb cannot be created below a volatile key. The server can
  // register first, so this exercises rollback without touching any real ACL.
  const parent = dirname(verbKey);
  execFileSync('reg.exe', ['add', dirname(parent), '/f', '/reg:64'], quiet);
  execFileSync('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $ErrorActionPreference = 'Stop'
    [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey(
      '${parent.slice('HKCU\\'.length)}', [Microsoft.Win32.RegistryKeyPermissionCheck]::ReadWriteSubTree,
      [Microsoft.Win32.RegistryOptions]::Volatile).Dispose()
  `], quiet);
  const setup = build('1.0.0.0', 'app');
  const enableBoth = '/MERGETASKS=contextmenu,desktopicon';
  const partial = install(setup, 0, enableBoth);
  const registration = problem(partial);
  assert.equal(registration.step, 'write_verb');
  assert.equal(registration.win32, undefined);
  assert.equal(registration.child_exit, undefined);
  assert.match(partial, /event=desktop_integration_warning\b.*reason=registration_failed\b.*recovery=removed\b/u);
  assert.match(partial, /event=desktop_completed\b.*outcome=partial\b/u);
  assert.doesNotMatch(partial, /event=desktop_failed\b/u);
  assertMenuUnregistered();
  assert.ok(!existsSync(pending));
  for (const file of [selector, join(app, 'windshare.exe'), startShortcut, desktopShortcut]) {
    assert.ok(existsSync(file), file);
  }

  execFileSync('reg.exe', ['delete', parent, '/f', '/reg:64'], quiet);
  unlinkSync(startShortcut);
  const repaired = run(setup, [], log);
  assert.match(repaired, /event=desktop_prepared\b.*action=repair\b/u);
  assert.doesNotMatch(repaired, /\baction=install\b/u);
  assert.match(repaired, /event=desktop_completed\b.*outcome=success\b/u);
  assertMenuRegistered();
  assert.ok(existsSync(startShortcut));
  const previous = join(app, 'versions', readFileSync(selector, 'utf8'));
  const fixed = build('1.1.0.0', 'fixed');
  const next = build('1.1.0.0', 'missing-shell');
  const provider = join(app, 'windshare-integration');
  // Fail after the COM server has switched, forcing a real rollback.
  chmodSync(provider, 0o444);
  try {
    const rolledBack = install(fixed, 0, enableBoth);
    const warning = problem(rolledBack);
    assert.equal(warning.win32, '5');
    assert.equal(warning.recovery, 'restored');
    assert.equal(warning.recovery_win32, undefined);
    assert.match(rolledBack, /event=desktop_integration_record_failed\b/u);
    assert.match(rolledBack, /event=desktop_integration_result\b.*outcome=restored\b/u);
    assertMenuRegistered(previous);
  } finally { chmodSync(provider, 0o666); }
  // Explorer may still use a generation older than the active app. Even with
  // a lost receipt the next failed upgrade must recover that exact provider.
  for (const receipt of ['missing', 'damaged']) {
    if (receipt === 'missing') unlinkSync(provider);
    else writeFileSync(provider, 'bad-record');
    const failed = install(next, 0, enableBoth);
    const warning = problem(failed);
    assert.equal(warning.step, 'check_shell_library');
    assert.equal(warning.win32, '2');
    assert.equal(readFileSync(provider, 'utf8'), basename(previous));
    assert.match(failed, /event=desktop_integration_result\b.*outcome=restored\b/u);
    assert.match(readFileSync(selector, 'utf8'), /^1\.1\.0\.0-/u);
    assertMenuRegistered(previous);
    assert.ok(existsSync(join(previous, 'windshare_shell.dll')));
  }
  // A matching leaf name outside the installation is not a trusted provider.
  unlinkSync(provider);
  const foreign = join(root, basename(previous), 'windshare_shell.dll');
  mkdirSync(dirname(foreign));
  copyFileSync(join(previous, 'windshare_shell.dll'), foreign);
  copyFileSync(join(previous, '.windshare'), join(dirname(foreign), '.windshare'));
  execFileSync('reg.exe', ['add', serverKey, '/ve', '/d', foreign, '/f', '/reg:64'], quiet);
  const uncertain = install(next, 0, enableBoth);
  assert.match(uncertain, /event=desktop_integration_warning\b.*recovery=unverified\b/u);
  assertMenuRegistered(dirname(foreign));
  assert.ok(!existsSync(provider));
  assert.ok(existsSync(join(previous, 'windshare_shell.dll')));

  install(fixed);
  assertMenuRegistered();
  assert.ok(!existsSync(previous));
});

test('failed file copy, host validation and publication preserve the installed generation', {
  skip: process.platform !== 'win32',
}, t => {
  const {
    app, build, dir, problem, identity, install, log, pending, selector, serverKey, state, uninstall,
    startShortcut, desktopShortcut, assertMenuRegistered,
  } = fixture(t);
  const old = build('1.9.0.0', 'old');
  const next = build('1.10.0.0', 'new');
  const invalid = build('1.11.0.0', 'invalid');
  // A locked extension from uninstall must not prevent reinstall. A foreign file
  // alongside it still disqualifies the directory, even with the right receipt.
  const retired = join(app, 'versions', '1.0.0.0-123-classic');
  mkdirSync(retired, { recursive: true });
  writeFileSync(join(retired, '.windshare'), identity + ':classic');
  writeFileSync(join(retired, 'windshare_shell.dll'), 'retired');
  // Even a shipped filename cannot turn an ordinary copied payload into an uninstall residue.
  const foreign = join(retired, 'windshare.ico');
  writeFileSync(foreign, 'preserve');
  install(old, preflightRejected);
  assert.equal(readFileSync(foreign, 'utf8'), 'preserve');
  unlinkSync(foreign);
  const first = operation(install(old));
  assert.equal(existsSync(retired), false);
  assert.equal(existsSync(desktopShortcut), false);
  const initial = dir();
  const launcher = join(app, 'windshare.exe');
  // The probe is shared by all fixture versions. Give the installed executable
  // a distinct PE overlay so a successful test requires restoring these bytes.
  const original = Buffer.concat([readFileSync(launcher), Buffer.from('installed version')]);
  writeFileSync(launcher, original);
  writeFileSync(state, 'active');
  function verify(expected, content) {
    assert.equal(dir(), expected);
    assert.ok(existsSync(startShortcut));
    assert.ok(existsSync(join(app, 'windshare.exe')));
    assert.equal(readFileSync(state, 'utf8'), 'active');
    assert.equal(readFileSync(join(expected, 'windshare_desktop.dll'), 'utf8'), content);
    assert.equal(readFileSync(join(expected, 'windshare_host.dll'), 'utf8'), content);
    assertMenuRegistered();
    assert.equal(readFileSync(join(expected, 'windshare_shell.dll'), 'utf8'), content);
  }
  verify(initial, 'old');
  const conflict = join(app, 'LICENSE');
  unlinkSync(conflict);
  mkdirSync(conflict);
  install(next, 5);
  rmdirSync(conflict);
  verify(initial, 'old');
  const uninstallKey = 'HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + identity + '}_is1';
  // A crash after the switch must finish that publication rather than reverting
  // to the pre-install snapshot, even if a subsequent candidate is invalid.
  copyFileSync(join(app, 'interrupted-install'), pending);
  execFileSync('reg.exe', ['add', serverKey, '/ve', '/d', 'interrupted', '/f', '/reg:64'], quiet);
  const failedCheck = install(invalid, setupFailed, '/MERGETASKS=!contextmenu');
  assert.match(failedCheck, /event=desktop_record_recovered\b.*phase=published\b/u);
  assert.notEqual(operation(failedCheck), first);
  assert.match(failedCheck, /event=desktop_started\b.*action=setup\b/u);
  assert.doesNotMatch(failedCheck, /\baction=install\b/u);
  const check = problem(failedCheck);
  assert.equal(check.action, 'upgrade');
  assert.equal(check.reason, 'verification_failed');
  assert.equal(check.step, 'host_check');
  assert.equal(check.child_exit, '7');
  assert.equal(check.win32, undefined);
  assert.equal(existsSync(pending), false);
  verify(initial, 'old');
  // Replay the actual snapshot from the failed probe, as if setup had exited
  // with Inno's new selections but the old generation still selected.
  copyFileSync(join(app, 'interrupted-install'), pending);
  for (const [field, value] of [
    ['DisplayVersion', '1.11.0.0'],
    ['Inno Setup: Selected Tasks', 'desktopicon'],
    ['Inno Setup: Deselected Tasks', 'contextmenu'],
    ['WindSharePublishedGeneration', 'publishing'],
  ]) {
    execFileSync('reg.exe', ['add', uninstallKey, '/v', field, '/d', value, '/f', '/reg:64'], quiet);
  }
  const oldCopy = join(initial, 'windshare.exe');
  writeFileSync(oldCopy, 'broken version copy');
  const replayed = install(invalid, setupFailed);
  assert.equal(problem(replayed).recovery, 'unchanged');
  assert.deepEqual(readFileSync(launcher), original);
  assert.match(replayed, /event=desktop_record_recovered\b.*phase=staged\b/u);
  assert.doesNotMatch(replayed, /event=desktop_integration\b/u);
  assert.match(replayed, /event=desktop_prepared\b.*mode=classic\b/u);
  assert.equal(existsSync(pending), false);
  const recovered = execFileSync('reg.exe', ['query', uninstallKey, '/reg:64'], quiet).toString();
  assert.match(recovered, /DisplayVersion\s+REG_SZ\s+1\.9\.0\.0\b/u);
  assert.match(recovered, /Selected Tasks\s+REG_SZ\s+contextmenu\b/u);
  assert.match(recovered, /Deselected Tasks\s+REG_SZ\s+desktopicon\b/u);
  verify(initial, 'old');
  // A failed switch must leave the working registration untouched.
  chmodSync(selector, 0o444);
  try {
    const rollback = install(next, setupFailed, '/MERGETASKS=!contextmenu,desktopicon');
    assert.doesNotMatch(rollback, /event=desktop_integration\b/u);
    assert.equal(existsSync(desktopShortcut), false);
    assert.match(rollback, /reason=selector_replace_failed\b.*recovery=restored\b/u);
  } finally { chmodSync(selector, 0o666); }
  verify(initial, 'old');

  assert.deepEqual(readFileSync(launcher), original);
  // Even a missing version copy must not prevent restoring the actual root launcher.
  unlinkSync(oldCopy);
  chmodSync(selector, 0o444);
  try {
    const summary = problem(install(next, setupFailed, '/LANG=english'));
    assert.equal(summary.reason, 'selector_replace_failed');
    assert.equal(summary.win32, '5');
    assert.equal(summary.recovery, 'restored');
    assert.deepEqual(readFileSync(launcher), original);
    assert.ok(!existsSync(pending));
  } finally { chmodSync(selector, 0o666); }
  verify(initial, 'old');

  const retiredDll = join(initial, 'windshare_shell.dll');
  chmodSync(retiredDll, 0o444);
  try {
    const retried = install(next, 0, '/MERGETASKS=desktopicon');
    assert.ok(existsSync(desktopShortcut));
    assert.match(retried, /event=desktop_retire_deferred\b.*reason=access_denied win32=5 recovery=retry_on_next_setup/u);
    assert.equal(existsSync(pending), false);
  } finally { chmodSync(retiredDll, 0o666); }
  const current = dir();
  verify(current, 'new');
  assert.deepEqual(readFileSync(launcher), readFileSync(join(current, 'windshare.exe')));
  assert.ok(!existsSync(join(current, 'launcher.previous')));
  // An absent selector must not turn an existing installation into a fresh one.
  unlinkSync(selector);
  assert.match(install(old, preflightRejected), /reason=downgrade\b/u);
  assert.equal(existsSync(selector), false);
  assert.ok(existsSync(join(current, 'windshare.exe')));
  const published = 'WindSharePublishedGeneration';
  execFileSync('reg.exe', ['delete', uninstallKey, '/v', published, '/f', '/reg:64'], quiet);
  // Inno's display metadata can belong to a build that never passed verification.
  assert.match(install(old, preflightRejected), /reason=version_unknown\b/u);
  execFileSync('reg.exe', ['add', uninstallKey, '/v', published, '/d', basename(current), '/f', '/reg:64'], quiet);
  execFileSync('reg.exe', ['delete', uninstallKey, '/v', 'DisplayVersion', '/f', '/reg:64'], quiet);
  writeFileSync(selector, 'bad-record');
  assert.match(install(old, preflightRejected), /reason=downgrade\b/u);
  const receipt = join(app, 'desktop.id');
  writeFileSync(receipt, 'foreign');
  try {
    install(next, preflightRejected);
    assert.equal(readFileSync(receipt, 'utf8'), 'foreign');
  } finally { writeFileSync(receipt, identity); }
  assert.match(install(next), /action=repair\b/u);
  verify(dir(), 'new');
  assert.equal(existsSync(initial), false);
  assert.equal(existsSync(current), false);
  install(old, preflightRejected);
  const repaired = dir();
  verify(repaired, 'new');
  unlinkSync(join(repaired, 'windshare_host.dll'));
  install(next);
  assert.notEqual(dir(), repaired);
  verify(dir(), 'new');
  assert.deepEqual(readdirSync(join(app, 'versions')), [basename(dir())]);
  install(old, 0, '/ALLOWDOWNGRADE=1');
  verify(dir(), 'old');
  install(next);
  install(build('1.9.0.0', 'development', { channel: 'development' }));
  verify(dir(), 'development');
  assert.ok(existsSync(desktopShortcut));
  const provider = join(app, 'windshare-integration');
  writeFileSync(pending, 'interrupted');
  for (const record of [selector, provider, pending, receipt, join(app, 'windshare.exe')]) {
    chmodSync(record, 0o444);
    try {
      const blocked = run(uninstall, [], log, uninstallAborted);
      const summary = problem(blocked);
      assert.equal(summary.stage, 'remove_state');
      assert.equal(summary.reason, 'access_denied');
      assert.equal(summary.win32, '5');
      assert.equal(summary.file, basename(record));
      assert.equal(summary.recovery, 'check_access_and_retry_uninstall');
      assert.ok(existsSync(uninstall));
      assert.ok(existsSync(desktopShortcut));
      assertMenuRegistered();
    } finally { chmodSync(record, 0o666); }
  }
  writeFileSync(selector, 'invalid');
  const removal = run(uninstall, [], log);
  assert.match(removal, /action=uninstall\b/u);
  assert.notEqual(operation(removal), first);
  assert.equal(existsSync(selector), false);
  assert.equal(existsSync(provider), false);
  assert.equal(existsSync(pending), false);
  assert.equal(readFileSync(state, 'utf8'), 'active');
  assert.equal(existsSync(join(app, 'versions')), false);
});

test('interrupted launcher replacement only rolls back verified transaction files', {
  skip: process.platform !== 'win32',
}, t => {
  const { app, root, build, dir, install, pending, problem, selector } = fixture(t);
  const invalid = build('2.1.0.0', 'invalid');
  const next = build('2.0.0.0', 'good');
  const script = join(root, 'test.iss');
  const crash = join(root, 'interrupted.exe');
  const abruptExit = 89;
  // Stop after the real swap, bypassing cleanup. Use the exact journal that
  // Setup persisted so the test also exercises crash ordering and replay.
  const source = readFileSync(script, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=interrupted');
  writeFileSync(script, source.replace(/#include "([^"]+activation\.iss)"/u, (_, path) =>
    "procedure ExitFixture(Code: LongWord); external 'ExitProcess@kernel32.dll stdcall';\n" +
    readFileSync(path, 'utf8').replace('Result := cfSelector;', '$& ExitFixture(' + abruptExit + ');')));
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);

  install(build('1.0.0.0', 'initial'));
  const previous = dir();
  const launcher = join(app, 'windshare.exe');
  const replacement = readFileSync(launcher);
  const original = Buffer.concat([replacement, Buffer.from('old launcher')]);
  writeFileSync(launcher, original);
  unlinkSync(join(previous, 'windshare.exe'));
  install(crash, abruptExit);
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
});

test('interrupted first extraction can be retried, uninstalled and installed again in place', {
  skip: process.platform !== 'win32',
}, async t => {
  const { root, app, build, install, log, pending, selector, uninstall, attemptKey, uninstallKey } = fixture(t);
  const setup = build('1.0.0.0', 'good');
  const script = join(root, 'test.iss');
  const crash = join(root, 'interrupted.exe');
  const abruptExit = 89;
  // Exit from inside a real file write, bypassing both Inno rollback and
  // DeinitializeSetup. Padding makes this deterministic without racing a timer.
  writeFileSync(join(root, 'stage', 'windshare_desktop.dll'), Buffer.alloc(12 * 1024 * 1024));
  const source = readFileSync(script, 'utf8').replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=interrupted');
  writeFileSync(script, source + `
procedure ExitFixture(Code: LongWord); external 'ExitProcess@kernel32.dll stdcall';
<event('CurInstallProgressChanged')>
procedure InterruptExtraction(CurProgress, MaxProgress: Integer);
begin
  if (MaxProgress > 0) and (CurProgress > MaxProgress div 2) then
    ExitFixture(${abruptExit});
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', script], quiet);
  const keyExists = key => spawnSync('reg.exe', ['query', key, '/reg:64'], quiet).status === 0;
  install(crash, abruptExit);
  assert.equal(keyExists(uninstallKey), false);
  assert.ok(keyExists(attemptKey));
  assert.ok(existsSync(uninstall));
  const before = readFileSync(pending, 'utf8');
  const payload = join(app, 'versions', before.split(/\r?\n/u)[1]);
  assert.ok(readdirSync(payload).some(file => file.endsWith('.tmp')));

  // Even a file looking like Inno's temporary output must be preserved.
  const foreign = join(payload, 'is-ABCDEFGHIJ.tmp');
  writeFileSync(foreign, 'personal');
  install(setup, preflightRejected);
  assert.equal(readFileSync(foreign, 'utf8'), 'personal');
  unlinkSync(foreign);
  writeFileSync(pending, before.replace('unpublished', 'publishing'));
  install(setup, preflightRejected);
  writeFileSync(pending, before);
  const moved = join(root, 'moved');
  renameSync(app, moved);
  try {
    run(setup, ['/DIR=' + moved], log, preflightRejected);
  } finally { renameSync(moved, app); }
  assert.ok(existsSync(uninstall));
  assert.equal(readFileSync(pending, 'utf8'), before);

  chmodSync(uninstall, 0o444);
  try {
    assert.match(install(setup, preflightRejected), /reason=first_install_cleanup_failed\b/u);
    assert.equal(readFileSync(pending, 'utf8'), before);
    assert.ok(existsSync(join(app, 'desktop.id')));
  } finally { chmodSync(uninstall, 0o666); }

  assert.match(install(crash, abruptExit), /event=desktop_attempt_recovered\b/u);
  assert.equal(existsSync(payload), false);
  assert.match(install(setup), /event=desktop_attempt_recovered\b/u);
  assert.ok(existsSync(selector));
  assert.equal(keyExists(attemptKey), false);
  assert.equal(readdirSync(join(app, 'versions')).length, 1);
  assert.equal(existsSync(join(app, 'unins001.exe')), false);
  run(uninstall, [], log);
  const deadline = Date.now() + quiet.timeout;
  while (existsSync(app) && readdirSync(app).length > 0) {
    assert.ok(Date.now() < deadline, 'uninstall left files in the original directory');
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  assert.match(install(setup), /action=install\b/u);
});

test('failed first publication, lost receipt and missing selector have distinct recovery policies', {
  skip: process.platform !== 'win32',
}, t => {
  const {
    app, root, build, install, log, selector, identity, uninstall, desktopShortcut, assertMenuRegistered, pending,
  } = fixture(t);
  const key = 'HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + identity + '}_is1';
  const invalid = build('2.0.0.0', 'invalid');
  const good = build('1.0.0.0', 'good');
  const older = build('0.9.0.0', 'older');
  const receipt = join(app, 'desktop.id');
  assert.match(install(invalid, setupFailed, '/MERGETASKS=!contextmenu,desktopicon'), /reason=verification_failed\b/u);
  assert.ok(!existsSync(selector));
  const failedRecord = execFileSync('reg.exe', ['query', key, '/reg:64'], quiet).toString();
  assert.doesNotMatch(failedRecord, /\b(DisplayVersion|MajorVersion|MinorVersion|VersionMajor|VersionMinor)\b/u);
  assert.ok(!existsSync(pending));
  assert.ok(existsSync(uninstall));
  // Recreate Inno's new key before the first host check could restore it.
  copyFileSync(join(app, 'interrupted-install'), pending);
  execFileSync('reg.exe', ['delete', key, '/v', 'WindSharePublishedGeneration', '/f', '/reg:64'], quiet);
  execFileSync('reg.exe', ['add', key, '/v', 'DisplayVersion', '/d', '2.0.0.0', '/f', '/reg:64'], quiet);
  const retry = install(good);
  assert.match(retry, /event=desktop_record_recovered\b.*phase=staged\b/u);
  assert.match(retry, /event=desktop_inspected\b.*publication=never\b/u);
  assert.match(retry, /event=desktop_prepared\b.*action=install\b/u);
  assertMenuRegistered();
  assert.ok(!existsSync(desktopShortcut));
  const second = join(root, 'elsewhere');
  const alternate = ['/DIR=' + second, '/REPLACEUNAVAILABLE=1', '/ALLOWDOWNGRADE=1'];
  const selected = readFileSync(selector);
  unlinkSync(receipt);
  try {
    assert.match(run(older, alternate, log, preflightRejected), /reason=missing ownership=corroborated\b/u);
    assert.match(install(older, preflightRejected), /reason=downgrade\b/u);
    unlinkSync(selector);
    try {
      assert.match(install(good, preflightRejected), /ownership=unverified\b/u);
    } finally { writeFileSync(selector, selected); }
    assert.ok(!existsSync(join(second, 'windshare.exe')));
    assert.match(install(good), /action=repair\b/u);
    assert.equal(readFileSync(receipt, 'utf8'), identity);
  } finally {
    if (!existsSync(receipt)) writeFileSync(receipt, identity);
  }

  // Both lost and partial writes need independent proof, even with explicit overrides.
  const active = readFileSync(selector);
  const marker = join(app, 'versions', active.toString(), '.windshare');
  const original = readFileSync(marker);
  const partial = identity.slice(0, -1);
  try {
    writeFileSync(receipt, partial);
    writeFileSync(marker, randomUUID() + ':classic');
    assert.match(install(good, preflightRejected), /ownership=unverified\b/u);
    assert.equal(readFileSync(receipt, 'utf8'), partial);
    writeFileSync(marker, original);
    assert.match(run(older, alternate, log, preflightRejected), /reason=truncated ownership=corroborated\b/u);
    assert.match(install(good), /action=repair\b/u);
    assert.equal(readFileSync(receipt, 'utf8'), identity);
    const foreign = randomUUID();
    writeFileSync(receipt, foreign);
    assert.match(run(good, alternate, log, preflightRejected), /ownership=conflict\b/u);
    assert.match(run(uninstall, [], log, uninstallAborted), /ownership=conflict\b/u);
    assert.equal(readFileSync(receipt, 'utf8'), foreign);
    assert.ok(!existsSync(second));
  } finally {
    if (existsSync(marker)) writeFileSync(marker, original);
    writeFileSync(receipt, identity);
  }

  unlinkSync(receipt);
  assert.match(run(uninstall, [], log), /reason=missing ownership=corroborated\b/u);
  assert.ok(!existsSync(selector));
});

async function waitForUninstaller(app) {
  // The Inno child finishes removing its own executable after its parent exits.
  const deadline = Date.now() + quiet.timeout;
  while (existsSync(app) && readdirSync(app).some(name => name.startsWith('unins000.'))) {
    assert.ok(Date.now() < deadline, 'uninstaller did not finish removing itself');
    await new Promise(resolve => setTimeout(resolve, 100));
  }
}

async function withReadLock(path, action) {
  // Node shares write and delete access. OpenRead denies both until stdin closes.
  const holder = spawn('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $ErrorActionPreference = 'Stop'
    $file = [IO.File]::OpenRead($env:LOCK_PATH)
    try { [Console]::WriteLine('ready'); [void][Console]::ReadLine() }
    finally { $file.Dispose() }
  `], { ...quiet, env: { ...process.env, LOCK_PATH: path }, stdio: ['pipe', 'pipe', 'inherit'] });
  const exited = once(holder, 'exit');
  try {
    const [ready] = await Promise.race([once(holder.stdout, 'data'), exited]);
    assert.equal(ready?.toString().trim(), 'ready', path);
    await action();
  } finally {
    holder.stdin.end();
    assert.equal((await exited)[0], 0);
  }
}

test('a lost payload marker does not strand a verified install after repair, upgrade or removal', {
  skip: process.platform !== 'win32',
}, async t => {
  const { app, build, dir, install, log, uninstall, uninstallKey } = fixture(t);
  const original = build('1.0.0.0', 'good');
  const newer = build('1.1.0.0', 'new');
  install(original);
  // A same-package repair can use its own digest. The subsequent upgrade
  // needs the fingerprint saved by the successful repair.
  execFileSync('reg.exe', ['delete', uninstallKey, '/v', 'WindSharePublishedPayload', '/f', '/reg:64'], quiet);
  for (const setup of [original, newer]) {
    const previous = dir();
    unlinkSync(join(previous, '.windshare'));
    const trace = install(setup);
    assert.match(trace, /event=desktop_retirement_recovered\b/u);
    assert.notEqual(dir(), previous);
    assert.ok(!existsSync(previous));
  }
  const active = dir();
  unlinkSync(join(active, '.windshare'));
  assert.match(run(uninstall, [], log), /event=desktop_retirement_recovered\b/u);
  await waitForUninstaller(app);
  assert.ok(!existsSync(active));
  install(newer);
});

test('missing receipts do not authorize deleting modified files, unknown folders or conflicting identities', {
  skip: process.platform !== 'win32',
}, async t => {
  const { app, build, dir, install, log, uninstall, uninstallKey } = fixture(t);
  const setup = build('1.0.0.0', 'good');
  install(setup);
  const modified = dir();
  unlinkSync(join(modified, '.windshare'));
  const icon = join(modified, 'windshare.ico');
  const copy = join(app, 'versions', '1.0.0.0-123-classic');
  mkdirSync(copy);
  for (const file of readdirSync(modified)) copyFileSync(join(modified, file), join(copy, file));
  writeFileSync(icon, 'my icon');
  const trace = install(setup);
  assert.match(trace, /event=desktop_generation_preserved\b.*reason=content_mismatch\b/u);
  assert.match(trace, /event=desktop_completed\b.*outcome=partial\b/u);

  const mixed = dir();
  unlinkSync(join(mixed, '.windshare'));
  const personal = join(mixed, 'personal.txt');
  writeFileSync(personal, 'mine');
  assert.match(install(setup), /event=desktop_generation_preserved\b.*reason=unexpected_contents\b/u);

  const disputed = dir();
  unlinkSync(join(disputed, '.windshare'));
  execFileSync('reg.exe', ['add', uninstallKey, '/v', 'WindSharePublishedGeneration', '/d', basename(copy), '/f', '/reg:64'], quiet);
  assert.doesNotMatch(install(setup), /event=desktop_retirement_recovered\b/u);
  const marker = join(dir(), '.windshare');
  const other = randomUUID() + ':classic';
  writeFileSync(marker, other);
  assert.match(run(uninstall, [], log), /event=desktop_generation_preserved\b/u);
  await waitForUninstaller(app);
  assert.equal(readFileSync(icon, 'utf8'), 'my icon');
  assert.equal(readFileSync(personal, 'utf8'), 'mine');
  assert.ok(existsSync(join(mixed, 'windshare_host.dll')));
  assert.ok(existsSync(join(disputed, 'windshare_host.dll')));
  assert.equal(readFileSync(marker, 'utf8'), other);
  assert.ok(existsSync(join(copy, 'windshare_host.dll')));
  install(setup, preflightRejected);
});

test('an unmarked sparse package with integration disabled retains only a cleanup receipt while locked', {
  skip: process.platform !== 'win32',
}, async t => {
  const { app, build, dir, install, log, uninstall } = fixture(t);
  const setup = build('1.0.0.0', 'sparse', { channel: 'development', registrationMode: 'sparse-msix' });
  const classic = build('2.0.0.0', 'classic');
  install(setup, 0, '/MERGETASKS=!contextmenu');
  const previous = dir();
  const marker = join(previous, '.windshare');
  unlinkSync(marker);
  await withReadLock(join(previous, 'Assets', 'logo-44.png'), async () => {
    const removal = run(uninstall, [], log);
    await waitForUninstaller(app);
    assert.match(removal, /event=desktop_retirement_recovered\b.*kind=manifest\b/u);
    assert.ok(!existsSync(marker));
    assert.ok(existsSync(join(previous, '.windshare-retired')));
  });
  install(classic);
  assert.ok(!existsSync(previous));
});

test('a busy previous Explorer provider can be retired and reinstalled in place', {
  skip: process.platform !== 'win32',
}, async t => {
  const { app, build, dir, install, log, uninstall, assertMenuRegistered, problem } = fixture(t);
  const good = build('1.0.0.0', 'valid');
  install(good);
  const previous = dir();
  install(build('1.1.0.0', 'broken-shell'));
  const active = dir();
  assert.notEqual(active, previous);
  assertMenuRegistered(previous);

  const receipt = join(previous, '.windshare');
  const retired = join(previous, '.windshare-retired');
  await withReadLock(join(previous, 'windshare_host.dll'), async () => {
    await withReadLock(receipt, () => {
      const failure = problem(run(uninstall, [], log, uninstallAborted));
      assert.equal(failure.reason, 'retirement_record_failed');
      assert.equal(failure.generation, basename(previous));
      assert.equal(failure.win32, '32');
      assert.equal(failure.recovery, 'check_access_and_retry_uninstall');
      assertMenuRegistered(previous);
      assert.equal(dir(), active);
      assert.ok(existsSync(join(app, 'windshare.exe')));
      assert.ok(existsSync(receipt));
    });

    const removal = run(uninstall, [], log);
    assert.match(removal, /event=desktop_retire_deferred\b.*reason=runtime_files_busy recovery=retry_on_next_setup/u);
    await waitForUninstaller(app);
    assert.ok(existsSync(retired));
    assert.ok(!existsSync(receipt));
    assert.ok(!existsSync(active));

    const foreign = join(previous, 'personal.txt');
    writeFileSync(foreign, 'mine');
    install(good, preflightRejected);
    assert.equal(readFileSync(foreign, 'utf8'), 'mine');
    unlinkSync(foreign);
    install(good);
    assertMenuRegistered();
    assert.ok(existsSync(retired));
  });
  install(good);
  assert.ok(!existsSync(previous));
});

test('reinstall accepts only the files left by a deferred uninstall', {
  skip: process.platform !== 'win32',
}, async t => {
  const { app, build, install, log, dir, uninstall, problem } = fixture(t);
  const setup = build('1.0.0.0', 'sparse', { channel: 'development', registrationMode: 'sparse-msix' });
  const classic = build('2.0.0.0', 'classic');
  install(setup, 0, '/MERGETASKS=!contextmenu');
  const retired = dir();
  const files = [join(retired, 'windshare.ico'), join(retired, 'Assets', 'logo-44.png')];
  writeFileSync(join(app, 'desktop.id'), '');
  for (const path of files) chmodSync(path, 0o444);
  try {
    // The image deletion failures only become known during cleanup. Even with
    // a truncated desktop.id, a failed rename must allow another uninstall.
    await withReadLock(join(retired, '.windshare'), () => {
      const failure = problem(run(uninstall, [], log, uninstallAborted));
      assert.equal(failure.reason, 'retirement_record_failed');
      assert.equal(failure.generation, basename(retired));
      assert.equal(failure.win32, '32');
      assert.equal(dir(), retired);
    });
    const removal = run(uninstall, [], log);
    assert.match(removal, /reason=truncated ownership=corroborated\b/u);
    assert.match(removal, /event=desktop_retire_deferred\b.*file=windshare\.ico\b/u);
    for (const path of files) assert.ok(existsSync(path));
    await waitForUninstaller(app);
    const foreign = join(retired, 'Assets', 'mine.png');
    writeFileSync(foreign, 'personal');
    install(classic, preflightRejected);
    assert.equal(readFileSync(foreign, 'utf8'), 'personal');
    unlinkSync(foreign);
    install(classic);
    for (const path of files) assert.ok(existsSync(path));
  } finally {
    for (const path of files) if (existsSync(path)) chmodSync(path, 0o666);
  }
  install(classic);
  assert.equal(existsSync(retired), false);
});

test('recreating the registered folder requires an explicit destination and preserves version history', {
  skip: process.platform !== 'win32',
}, t => {
  const { app, root, build, install, log, startShortcut, desktopShortcut, assertMenuRegistered, verifyLinks } = fixture(t);
  const setup = build('2.0.0.0', 'current');
  const replace = '/REPLACEUNAVAILABLE=1';
  install(setup, 0, '/MERGETASKS=desktopicon');
  const backup = join(root, 'backup');
  renameSync(app, backup);
  try {
    assert.match(install(setup, preflightRejected), /ownership=location_missing\b/u);
    assert.match(run(setup, [replace], log, preflightRejected), /ownership=location_missing\b/u);
    assert.match(install(build('1.0.0.0', 'older'), preflightRejected, replace), /reason=downgrade\b/u);
    assert.ok(!existsSync(app));

    mkdirSync(app);
    try {
      assert.match(install(setup, preflightRejected, replace), /ownership=unverified\b/u);
    } finally { rmdirSync(app); }

    const recovered = install(setup, 0, replace);
    assert.match(recovered, /ownership=location_missing\b.*publication=record_only\b/u);
    assert.match(recovered, /event=desktop_completed\b.*action=repair\b/u);
    assertMenuRegistered();
    verifyLinks(startShortcut, desktopShortcut);
    assert.ok(existsSync(join(backup, 'windshare.exe')));
  } finally {
    if (!existsSync(app)) renameSync(backup, app);
  }
});

test('a missing drive requires deliberate replacement and preserves downgrade protection', {
  skip: process.platform !== 'win32',
}, t => {
  const {
    app, root, build, install, log, problem, startShortcut, desktopShortcut, assertMenuRegistered, verifyLinks,
    assertDesktopTask,
  } = fixture(t);
  const setup = build('2.0.0.0', 'current');
  const drive = join(root, 'drive');
  const original = join(drive, 'original');
  const detached = join(root, 'detached');
  run(setup, ['/DIR=' + original, '/MERGETASKS=desktopicon'], log);
  const oldLink = readFileSync(startShortcut);
  const oldDesktop = readFileSync(desktopShortcut);
  // An absent parent must not be recreated by an in-place recovery.
  renameSync(drive, detached);
  const replace = '/REPLACEUNAVAILABLE=1';
  assert.match(run(setup, ['/DIR=' + original, replace], log, preflightRejected), /ownership=location_missing\b/u);
  assert.ok(!existsSync(drive));
  assert.match(install(setup, preflightRejected), /ownership=location_missing\b/u);
  assert.match(install(build('1.0.0.0', 'older'), preflightRejected, replace), /reason=downgrade\b/u);
  // A failed move can leave the new directory registered while both links still point to the missing drive.
  const failed = install(build('2.1.0.0', 'invalid-probe'), setupFailed, replace, '/MERGETASKS=!desktopicon');
  const launch = problem(failed);
  assert.equal(launch.step, 'host_check');
  // The system error for a malformed executable can vary. No child ran.
  assert.match(launch.win32, /^[1-9]\d*$/u);
  assert.equal(launch.child_exit, undefined);
  assert.match(failed, /ownership=location_missing\b.*publication=record_only\b/u);
  assert.deepEqual(readFileSync(startShortcut), oldLink);
  assert.deepEqual(readFileSync(desktopShortcut), oldDesktop);
  assert.match(install(setup), /ownership=verified\b.*publication=record_only\b/u);
  assertMenuRegistered();
  assertDesktopTask(true);
  verifyLinks(startShortcut, desktopShortcut);
  assert.ok(existsSync(join(detached, 'original', 'windshare.exe')));
  renameSync(detached, drive);
  run(join(original, 'unins000.exe'), [], log, uninstallAborted);
  assertMenuRegistered();
  assert.ok(existsSync(join(original, 'windshare.exe')));
});

test('user commands survive opt-out and uninstall, with one usable Start menu alternative', {
  skip: process.platform !== 'win32',
}, t => {
  const { build, install, log, uninstall, startShortcut, desktopShortcut, verifyLinks, assertDesktopTask } = fixture(t);
  const setup = build('1.0.0.0', 'app');
  install(setup, 0, '/TASKS=desktopicon');
  execFileSync('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $ErrorActionPreference = 'Stop'
    $shell = New-Object -ComObject WScript.Shell
    $desktop = $shell.CreateShortcut($env:TEST_DESKTOP)
    $desktop.Arguments = '--host-check'
    $desktop.Save()
    $start = $shell.CreateShortcut($env:TEST_START)
    $start.TargetPath = $env:TEST_START + '.other.exe'
    $start.Save()
  `], { ...quiet, env: { ...process.env, TEST_DESKTOP: desktopShortcut, TEST_START: startShortcut } });
  const start = readFileSync(startShortcut);
  const desktop = readFileSync(desktopShortcut);
  const folder = dirname(startShortcut);
  install(setup, 0, '/TASKS=contextmenu');
  const alternatives = readdirSync(folder).filter(name => name !== basename(startShortcut));
  assert.equal(alternatives.length, 1);
  const alternate = join(folder, alternatives[0]);
  verifyLinks(alternate);
  const published = readFileSync(alternate);
  assert.match(install(setup), /event=desktop_completed\b.*outcome=success\b/u);
  assertDesktopTask(false);

  const conflict = install(setup, 0, '/MERGETASKS=desktopicon');
  assert.match(conflict, /event=desktop_shortcut_occupied\b.*link=desktop\b/u);
  assert.match(conflict, /event=desktop_shortcut_failed\b.*start_menu=1 desktop=0\b/u);
  assert.match(conflict, /event=desktop_completed\b.*outcome=partial\b/u);
  assert.deepEqual(readdirSync(dirname(desktopShortcut)), [basename(desktopShortcut)]);
  assert.deepEqual(readFileSync(desktopShortcut), desktop);
  assert.equal(readdirSync(folder).length, 2);
  assert.deepEqual(readFileSync(alternate), published);
  run(uninstall, [], log);
  assert.ok(!existsSync(alternate));
  assert.deepEqual(readFileSync(startShortcut), start);
  assert.deepEqual(readFileSync(desktopShortcut), desktop);
  unlinkSync(startShortcut);
  unlinkSync(desktopShortcut);
});

test('cleanup follows installed files across Explorer opt-out and package changes', {
  skip: process.platform !== 'win32',
}, t => {
  const { build, dir, install, log, uninstall, startShortcut, desktopShortcut, assertDesktopTask } = fixture(t);
  const next = build('1.10.0.0', 'classic');
  install(next);
  // Opting out of Explorer does not change the files installed by a sparse build.
  const classic = dir();
  // This desktop link was never published by Setup, even though its target is identical.
  mkdirSync(dirname(desktopShortcut), { recursive: true });
  copyFileSync(startShortcut, desktopShortcut);
  const copied = readFileSync(desktopShortcut);
  // A user can customize a managed link without changing its command line.
  execFileSync('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $ErrorActionPreference = 'Stop'
    $link = (New-Object -ComObject WScript.Shell).CreateShortcut($env:TEST_SHORTCUT)
    $link.Description = 'Personal shortcut'
    $link.Save()
  `], { ...quiet, env: { ...process.env, TEST_SHORTCUT: startShortcut } });
  const customized = readFileSync(startShortcut);
  assert.notDeepEqual(customized, copied);
  mkdirSync(join(classic, 'Assets'));
  const replacement = join(classic, 'windshare.ico');
  unlinkSync(replacement);
  mkdirSync(replacement);
  writeFileSync(join(replacement, 'user.txt'), 'mine');
  const classicFile = join(classic, 'Assets', 'logo-personal.png');
  writeFileSync(classicFile, 'mine');
  const sparseSetup = build('1.10.0.0', 'sparse', { channel: 'development', registrationMode: 'sparse-msix' });
  install(sparseSetup, 0, '/MERGETASKS=!contextmenu');
  assertDesktopTask(true);
  assert.equal(readFileSync(classicFile, 'utf8'), 'mine');
  const sparse = dir();
  const image = join(sparse, 'Assets', 'logo-44.png');
  assert.ok(existsSync(image));
  const personal = join(sparse, 'Assets', 'logo-personal.png');
  writeFileSync(personal, 'mine');
  const outside = join(sparse, 'logo-outside.png');
  writeFileSync(outside, 'mine');
  writeFileSync(join(sparse, 'resources.resfiles'), 'Assets\\..\\logo-outside.png\r\n', { flag: 'a' });
  const repair = install(next, 0, '/MERGETASKS=contextmenu,desktopicon');
  assert.match(repair, /event=desktop_completed\b.*outcome=success\b/u);
  assert.deepEqual(readdirSync(dirname(startShortcut)), [basename(startShortcut)]);
  assert.equal(existsSync(image), false);
  assert.equal(readFileSync(personal, 'utf8'), 'mine');
  assert.equal(readFileSync(outside, 'utf8'), 'mine');

  const removal = run(uninstall, [], log);
  assert.match(removal, /link=desktop reason=unmanaged\b/u);
  assert.match(removal, /link=start_menu reason=modified\b/u);
  assert.deepEqual(readFileSync(startShortcut), customized);
  assert.deepEqual(readFileSync(desktopShortcut), copied);
  unlinkSync(startShortcut);
  unlinkSync(desktopShortcut);
  assert.equal(readFileSync(personal, 'utf8'), 'mine');
  assert.equal(readFileSync(classicFile, 'utf8'), 'mine');
  assert.equal(readFileSync(join(replacement, 'user.txt'), 'utf8'), 'mine');
  assert.equal(existsSync(join(classic, '.windshare')), false);
});

test('desktop changes follow the current icon and explicit choices, independently of Explorer', {
  skip: process.platform !== 'win32',
}, t => {
  const { build, install, desktopShortcut, startShortcut, assertMenuUnregistered, log, verifyLinks } = fixture(t);
  const initial = build('1.0.0.0', 'first');
  const upgrade = build('2.0.0.0', 'second');
  install(initial, 0, '/MERGETASKS=!contextmenu,desktopicon');
  verifyLinks(desktopShortcut, startShortcut);
  const start = readFileSync(startShortcut);
  unlinkSync(desktopShortcut);
  run(upgrade, [], log);
  assert.ok(!existsSync(desktopShortcut));
  assert.deepEqual(readFileSync(startShortcut), start);
  assertMenuUnregistered();

  install(upgrade, 0, '/MERGETASKS=desktopicon');
  verifyLinks(desktopShortcut, startShortcut);
  const desktop = readFileSync(desktopShortcut);
  chmodSync(desktopShortcut, 0o444);
  try {
    const partial = install(upgrade, 0, '/MERGETASKS=!desktopicon');
    assert.match(partial, /event=desktop_shortcut_removal_failed\b.*link=desktop reason=access_denied\b/u);
    assert.match(partial, /event=desktop_completed\b.*outcome=partial\b/u);
  } finally { chmodSync(desktopShortcut, 0o666); }
  // The last saved task is now unchecked, but deleting this icon still requires an explicit request.
  install(upgrade, 0, '/MERGETASKS=contextmenu');
  assert.deepEqual(readFileSync(desktopShortcut), desktop);
  install(upgrade, 0, '/MERGETASKS=!desktopicon');
  assert.ok(!existsSync(desktopShortcut));
  assert.deepEqual(readFileSync(startShortcut), start);
});
