import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import {
  chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync,
  readdirSync, rmdirSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { rm } from 'node:fs/promises';
import { basename, join } from 'node:path';
import { test } from 'node:test';
import { findInnoCompiler } from '../../../desktop/install/windows/build-installer.mjs';
import { renderInnoScript } from '../../../desktop/install/windows/inno.mjs';
import { resolveWindowsPackagingPlan } from '../../../desktop/install/windows/plan.mjs';

const quiet = { windowsHide: true, timeout: 30_000 };
const silent = ['/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART'];

function run(exe, args, log, success = true) {
  const result = spawnSync(exe, [...silent, ...args, '/LOG=' + log], quiet);
  if (result.error) throw result.error;
  if ((result.status === 0) !== success) {
    assert.fail(`Setup exit ${result.status}\n` + readFileSync(log, 'utf8').slice(-2500));
  }
}

function fixture(root) {
  const identity = randomUUID();
  const staging = join(root, 'stage');
  const name = 'WindShareTest-' + identity;
  const compiler = findInnoCompiler();
  assert.ok(compiler);
  mkdirSync(staging);
  mkdirSync(join(staging, 'identity'));
  mkdirSync(join(staging, 'THIRD_PARTY_LICENSES'));
  writeFileSync(join(staging, 'identity', 'desktop.id'), identity);
  for (const file of ['LICENSE', 'NOTICE', 'README.txt', 'windshare.ico', 'THIRD_PARTY_LICENSES/example']) {
    writeFileSync(join(staging, file), 'fixture');
  }

  // Exercise the real installer with a tiny deterministic host probe. No desktop build required.
  const probe = join(root, 'probe.cs');
  writeFileSync(probe, `
    using System.IO;
    class Probe {
      static int Main() {
        return File.ReadAllText("windshare_host.dll") == "invalid" ? 7 : 0;
      }
    }`);
  execFileSync(join(process.env.SystemRoot, 'Microsoft.NET/Framework64/v4.0.30319/csc.exe'),
    ['/nologo', '/target:winexe', '/out:' + join(staging, 'windshare.exe'), probe], quiet);
  copyFileSync(join(staging, 'windshare.exe'), join(staging, 'windshare-launcher.exe'));

  // No real Explorer verb, COM server, profile state or shortcuts enter this test.
  const shell = readFileSync(new URL('../../../desktop/install/windows/shell.iss', import.meta.url), 'utf8')
    .replaceAll('Software\\Classes\\CLSID\\', 'Software\\' + name + '\\')
    .replaceAll('Software\\Classes\\AllFilesystemObjects\\shell\\', 'Software\\' + name + '\\');
  writeFileSync(join(root, 'test-shell.iss'), shell);

  function build(version, content, channel = 'release') {
    const { config, displayVersion } = resolveWindowsPackagingPlan({
      channel, registrationMode: 'classic', packageVersion: version,
    });
    const outputBaseName = 'setup-' + content + '-' + channel;
    const script = renderInnoScript({
      config: { ...config, innoAppId: identity, clsid: identity, name, displayName: name, verbKey: name,
        installSubdir: name, superShareStateRelPath: 'Temp\\' + basename(root) + '\\activation' },
      displayVersion, stagingDir: staging, outputDir: root, outputBaseName, compression: 'none',
    }).replace(/^SetupIconFile=.*$/mu, '')
      .replace(/^#include ".*[\\/]shell\.iss"$/mu, '#include "test-shell.iss"')
      .replaceAll('{autoprograms}', root).replaceAll('{autodesktop}', root);
    assert.ok(script.includes('#include "test-shell.iss"'));
    for (const file of ['windshare_host.dll', 'windshare_shell.dll']) writeFileSync(join(staging, file), content);
    const path = join(root, 'test.iss');
    writeFileSync(path, '\uFEFF' + script);
    execFileSync(compiler, ['/Q', path], quiet);
    return join(root, outputBaseName + '.exe');
  }
  return { build, name, identity };
}

test('failed file copy, host validation and publication preserve the installed generation', {
  skip: process.platform !== 'win32',
}, t => {
  const root = mkdtempSync(join(process.env.LOCALAPPDATA, 'Temp', 'windshare-test-'));
  const app = join(root, 'Desktop App');
  const log = join(root, 'install.log');
  const uninstall = join(app, 'unins000.exe');
  const { build, name, identity } = fixture(root);
  const selector = join(app, 'windshare-active');
  const state = join(root, 'activation');
  const dir = () => join(app, 'versions', readFileSync(selector, 'utf8'));
  const install = (exe, success = true, ...extra) => run(exe, ['/DIR=' + app, ...extra], log, success);
  t.after(async () => {
    if (existsSync(uninstall)) run(uninstall, [], log);
    // The uninstaller's temporary child finishes deleting its own log after the parent exits.
    spawnSync('reg.exe', ['delete', 'HKCU\\Software\\' + name, '/f', '/reg:64'], quiet);
    await rm(root, { recursive: true, force: true, maxRetries: 15, retryDelay: 100 });
  });
  const old = build('1.9.0.0', 'old');
  const next = build('1.10.0.0', 'new');
  const invalid = build('1.11.0.0', 'invalid');
  // A locked extension from uninstall must not prevent reinstall. A foreign file
  // alongside it still disqualifies the directory, even with the right receipt.
  const retired = join(app, 'versions', '1.0.0.0-123-classic');
  mkdirSync(retired, { recursive: true });
  writeFileSync(join(retired, '.windshare'), identity);
  writeFileSync(join(retired, 'windshare_shell.dll'), 'retired');
  const foreign = join(retired, 'unrelated');
  writeFileSync(foreign, 'preserve');
  install(old, false);
  assert.equal(readFileSync(foreign, 'utf8'), 'preserve');
  unlinkSync(foreign);
  install(old);
  assert.equal(existsSync(retired), false);
  const initial = dir();
  writeFileSync(state, 'active');
  function verify(expected, content) {
    assert.equal(dir(), expected);
    assert.ok(existsSync(join(root, name + '.lnk')));
    assert.ok(existsSync(join(app, 'windshare.exe')));
    assert.equal(readFileSync(state, 'utf8'), 'active');
    assert.ok(existsSync(join(expected, 'windshare.exe')));
    assert.equal(readFileSync(join(expected, 'windshare_host.dll'), 'utf8'), content);
    const server = execFileSync('reg.exe', ['query',
      'HKCU\\Software\\' + name + '\\{' + identity + '}\\InprocServer32', '/ve', '/reg:64'], quiet);
    assert.ok(server.toString().includes(join(expected, 'windshare_shell.dll')), server.toString());
    assert.equal(readFileSync(join(expected, 'windshare_shell.dll'), 'utf8'), content);
  }
  verify(initial, 'old');
  const conflict = join(app, 'LICENSE');
  unlinkSync(conflict);
  mkdirSync(conflict);
  install(next, false);
  rmdirSync(conflict);
  verify(initial, 'old');
  // Simulate interruption between COM registration and publishing the selector.
  const serverKey = 'HKCU\\Software\\' + name + '\\{' + identity + '}\\InprocServer32';
  execFileSync('reg.exe', ['add', serverKey, '/ve', '/d', 'interrupted', '/f', '/reg:64'], quiet);
  writeFileSync(join(app, 'windshare-pending'), 'interrupted');
  install(invalid, false, '/MERGETASKS=!contextmenu');
  assert.equal(existsSync(join(app, 'windshare-pending')), false);
  verify(initial, 'old');
  // Prevent the commit only after registration has changed, forcing compensation.
  chmodSync(selector, 0o444);
  try { install(next, false); } finally { chmodSync(selector, 0o666); }
  verify(initial, 'old');
  install(next);
  const current = dir();
  verify(current, 'new');
  assert.equal(existsSync(initial), false);
  install(old, false);
  verify(current, 'new');
  unlinkSync(join(current, 'windshare_host.dll'));
  install(next);
  assert.notEqual(dir(), current);
  verify(dir(), 'new');
  assert.deepEqual(readdirSync(join(app, 'versions')), [basename(dir())]);
  install(old, true, '/ALLOWDOWNGRADE=1');
  verify(dir(), 'old');
  install(next);
  install(build('1.9.0.0', 'development', 'development'));
  verify(dir(), 'development');
});
