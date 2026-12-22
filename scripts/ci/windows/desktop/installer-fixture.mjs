import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import {
  copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync,
} from 'node:fs';
import { rm } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { renderInnoScript } from '../../../../desktop/install/windows/inno.mjs';
import { packagedAppUserModelId } from '../../../../desktop/install/windows/metadata.mjs';
import { resolveWindowsPackagingPlan } from '../../../../desktop/install/windows/plan.mjs';

export const quiet = { windowsHide: true, timeout: 30_000 };
export const setupFailed = 20;
export const rollbackFailed = 21;
export const preflightRejected = 7;
export const uninstallAborted = 1;
const silent = ['/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART'];

export function run(exe, args, log, expected = 0) {
  const result = spawnSync(exe, [...silent, ...args, '/LOG=' + log], {
    ...quiet, env: { ...process.env, TEMP: dirname(log), TMP: dirname(log) },
  });
  if (result.error) throw result.error;
  if (!existsSync(log)) {
    throw new Error(`Installer ${exe} exited with ${result.status ?? result.signal} before writing ${log}`);
  }
  const trace = readFileSync(log, 'utf8');
  assert.equal(result.status, expected, trace.slice(-2500));
  return trace;
}

export function operation(trace) {
  const ids = new Set(Array.from(trace.matchAll(/\boperation=([\w-]+)/gu), match => match[1]));
  assert.equal(ids.size, 1);
  return [...ids][0];
}

export function assertLaunchers(app, appUserModelId, shortcuts) {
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

export function fixture(t, {
  nativeArchitecture = process.arch,
  firewall,
} = {}) {
  const compiler = findInnoCompiler();
  assert.ok(compiler);
  const root = mkdtempSync(join(process.env.LOCALAPPDATA, 'Temp', 'windshare-test-'));
  const staging = join(root, 'stage');
  const identity = randomUUID();
  const name = 'WindShareTest-' + identity;
  const clsid = randomUUID();
  // Setup runs on the test machine. The simulated native processor and packaged
  // DLL architecture still drive the real Explorer eligibility and recovery logic.
  const disabled = Buffer.from('exit 1', 'utf16le').toString('base64');
  const environment = {
    setupArchitecture: process.arch,
    nativeArchitecture,
    classesKey: 'Software\\' + name,
    programs: join(root, 'Start Menu'),
    desktop: join(root, 'Desktop'),
    // Only fixture executables have a headless interactive mode. Production
    // always consults WizardSilent() and has no command-line override.
    firewall: {
      ...(firewall ?? { add: disabled, remove: disabled }),
      silent: "WizardSilent() and (ExpandConstant('{param:PROBEINTERACTIVE|0}') <> '1')",
      uninstallSilent: "UninstallSilent() and (ExpandConstant('{param:PROBEINTERACTIVE|0}') <> '1')",
      confirmRemoval: "ExpandConstant('{param:PROBEREMOVE|0}') = '1'",
    },
  };
  const registry = 'HKCU\\' + environment.classesKey;
  const shortcutKey = registry + '.Shortcuts';
  const firewallKey = registry + '.Firewall';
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
      for (const key of [registry, shortcutKey, firewallKey, attemptKey, uninstallKey]) {
        spawnSync('reg.exe', ['delete', key, '/f', '/reg:64'], quiet);
      }
      // The uninstaller's temporary child finishes deleting its own log after the parent exits.
      await Promise.all([app, root].map(path =>
        rm(path, { recursive: true, force: true, maxRetries: 15, retryDelay: 100 })));
    }
  });
  stageProbe(staging, identity, clsid);
  let buildNumber = 0;

  function build(version, content, {
    channel = 'release', registrationMode = 'classic', architecture = process.arch, signTool,
  } = {}) {
    if (registrationMode === 'sparse-msix') {
      mkdirSync(join(staging, 'Assets'), { recursive: true });
      for (const file of ['resources.pri', 'identity/identity.json', 'identity/AppxManifest.xml',
        'register-identity.ps1', 'Assets/logo-44.png']) writeFileSync(join(staging, file), 'fixture');
      writeFileSync(join(staging, 'resources.resfiles'), '\uFEFFAssets\\logo-44.png\r\n');
    }
    const plan = resolveWindowsPackagingPlan({ channel, registrationMode, packageVersion: version });
    const { config } = plan.forTarget(architecture);
    // A reinstall can reuse identical payload bytes while testing two distinct installers.
    const outputBaseName = `setup-${++buildNumber}-${content}-${channel}`;
    const probe = join(staging, 'windshare-probe.exe');
    if (content === 'invalid-probe') writeFileSync(probe, 'broken');
    else copyFileSync(join(staging, 'windshare.exe'), probe);
    for (const file of ['windshare_desktop.dll', 'windshare_host.dll', 'windshare_shell.dll']) writeFileSync(join(staging, file), content);
    const script = renderInnoScript({
      signTool: signTool?.name,
      config: {
        ...config, innoAppId: identity, clsid, name, displayName: name, verbKey: name,
        installSubdir: name,
      },
      environment, displayVersion: plan.displayVersion, stagingDir: staging, outputDir: root, outputBaseName, compression: 'none',
    });
    const path = join(root, 'test.iss');
    // /DIR isolates only the binaries. A reintroduced profile deletion must hit the fixture.
    writeFileSync(path, '\uFEFF' + script.replaceAll('{localappdata}', () => profile));
    execFileSync(compiler, ['/Q', ...(signTool ? [signTool.option] : []), path], quiet);
    return join(root, outputBaseName + '.exe');
  }

  return {
    root, app, build, dir, problem, identity, name, install, log, pending, selector, serverKey, state, uninstall,
    attemptKey, uninstallKey, firewallKey, assertDesktopTask,
    startShortcut, desktopShortcut, assertMenuRegistered, assertMenuUnregistered, verbKey,
    verifyLinks: (...paths) => assertLaunchers(app, name, paths),
  };
}
