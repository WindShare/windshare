import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, rm, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { desktopArtifacts, testedDesktopExecutable, windowsInstallerArtifacts } from './build.mjs';

const hostPackage = 'path+file:///checkout/desktop/crates/windshare-host#0.1.0';
const compilerArtifact = (packageId, name, kind, executable, isTest = false) => ({
  reason: 'compiler-artifact', package_id: packageId,
  target: { name, kind: [kind] }, profile: { test: isTest }, executable,
});
const hostArtifact = compilerArtifact(hostPackage, 'windshare_host', 'lib', null);
const hostBuild = outDir => ({
  reason: 'build-script-executed', package_id: hostPackage, out_dir: outDir,
});

test('desktop commands run through a linked checkout', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-entry-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const link = join(dir, 'desktop');
  await symlink(import.meta.dirname, link, process.platform === 'win32' ? 'junction' : 'dir');

  // Invalid arguments reach each command's own validation without starting a native build.
  for (const [entry, args, expected] of [
    ['build.mjs', [], /Expected a Cargo build command/u],
    ['package.mjs', ['invalid'], /Expected debug or release profile/u],
  ]) {
    const result = spawnSync(process.execPath, [join(link, entry), ...args], { encoding: 'utf8' });
    assert.ifError(result.error);
    assert.equal(result.status, 1, entry);
    assert.match(result.stderr, expected);
  }
});

test('Explorer DLL selection follows matching Cargo artifact, excluding tests and import libraries', () => {
  const executable = '/custom/debug/windshare.exe';
  const shell = '/custom/debug/windshare_shell.dll';
  assert.equal(desktopArtifacts([
    hostBuild('/custom/host/out'), hostArtifact,
    compilerArtifact('desktop', 'windshare', 'bin', executable),
    { ...compilerArtifact('shell', 'windshare_shell', 'cdylib', null, true), filenames: ['/tests/shell.dll'] },
    { ...compilerArtifact('other', 'unrelated', 'cdylib', null), filenames: ['/wrong/shell.dll'] },
    { ...compilerArtifact('shell', 'windshare_shell', 'cdylib', null), filenames: [
      '/custom/debug/windshare_shell.dll.lib', '/custom/debug/windshare_shell.rlib', shell,
    ] },
  ]).shell, shell);
});

for (const fresh of [false, true]) {
  test(`native artifacts follow Cargo messages with fresh=${fresh}`, () => {
    const executable = '/custom-target/x86_64-pc-windows-msvc/debug/windshare.exe';
    const hostDirectory = '/independent-build/windshare-host/hash/out';
    const messages = [
      hostBuild(hostDirectory),
      { ...hostArtifact, fresh },
      compilerArtifact('desktop', 'windshare', 'bin', '/tests/windshare.exe', true),
      { ...compilerArtifact('desktop', 'windshare', 'bin', executable), fresh },
      { reason: 'build-script-executed', package_id: 'unrelated', out_dir: '/stale/out' },
    ];
    assert.deepEqual(desktopArtifacts(messages), { executable, hostDirectory });
  });
}

test('the desktop and Windows installer require their own binaries even with all features enabled', () => {
  const hostDirectory = '/custom/build/host/out';
  const app = compilerArtifact('desktop', 'windshare', 'bin', '/debug/windshare.exe');
  const bootstrap = compilerArtifact('desktop', 'windshare-bootstrap', 'bin', '/debug/windshare-bootstrap.exe');
  const probe = compilerArtifact('desktop', 'windshare-probe', 'bin', '/debug/windshare-probe.exe');
  const renderer = compilerArtifact('shell', 'package_assets', 'example', '/custom/examples/package_assets.exe');
  const dll = '/custom/examples/windshare_runtime.dll';
  const runtime = {
    ...compilerArtifact('desktop', 'windshare_runtime', 'example', null),
    filenames: [dll + '.lib', dll + '.exp', dll], fresh: true,
  };
  const shared = [hostArtifact, hostBuild(hostDirectory), probe, runtime];
  const messages = [...shared, app, bootstrap, { ...renderer, fresh: true }];
  assert.equal(desktopArtifacts(messages).executable, app.executable);
  const installer = windowsInstallerArtifacts(messages);
  assert.equal(installer.executable, bootstrap.executable);
  assert.equal(installer.probe, probe.executable);
  assert.equal(installer.assetRenderer, renderer.executable);
  assert.equal(installer.runtime, dll);
  assert.equal(installer.library, join(hostDirectory, 'windshare_host.dll'));

  assert.throws(() => windowsInstallerArtifacts([
    hostArtifact, hostBuild(hostDirectory), bootstrap, probe, renderer,
    { ...runtime, profile: { test: true } },
    { ...runtime, filenames: [dll + '.lib'] },
    { ...compilerArtifact('desktop', 'windshare_desktop', 'cdylib', null), filenames: ['/stale/runtime.dll'] },
  ]), /desktop runtime/u);
  assert.throws(() => windowsInstallerArtifacts([
    ...shared, bootstrap,
    compilerArtifact('other', 'package_assets', 'bin', '/wrong/package_assets.exe'),
    { ...renderer, profile: { test: true } },
  ]), /package_assets/u);
  assert.throws(() => desktopArtifacts([...shared, bootstrap]), /windshare binary/u);
  assert.throws(() => windowsInstallerArtifacts([...shared, app, {
    ...bootstrap, profile: { test: true },
  }]), /windshare-bootstrap/u);
});

test('the profiling probe uses the feature-enabled application from the tested package', () => {
  const suite = 'motion_profile_tests';
  const feature = 'motion-profile';
  const harness = compilerArtifact('desktop', suite, 'test', '/tests/harness', true);
  const app = {
    ...compilerArtifact('desktop', 'windshare', 'bin', '/custom/target/windshare'),
    features: [feature], fresh: true,
  };
  const unrelated = { ...app, package_id: 'other', executable: '/other/windshare' };
  const unitTest = { ...app, profile: { test: true }, executable: '/tests/windshare' };
  const select = messages => testedDesktopExecutable(messages, suite, feature);
  assert.equal(select([unrelated, unitTest, app, harness]), app.executable);
  assert.throws(() => select([app]), /integration test/u);
  assert.throws(() => select([harness, unrelated, unitTest]), /motion-profile/u);
  assert.throws(() => select([harness, { ...app, features: [] }]), /motion-profile/u);
});

test('missing host build output cannot reuse another package output', () => {
  assert.throws(() => desktopArtifacts([
    hostArtifact,
    compilerArtifact('desktop', 'windshare', 'bin', '/target/debug/windshare.exe'),
    { reason: 'build-script-executed', package_id: 'unrelated', out_dir: '/stale/out' },
  ]), /did not report/u);
});

test('a test executable cannot be packaged as the desktop application', () => {
  assert.throws(() => desktopArtifacts([
    hostBuild('/build/host/out'), hostArtifact,
    compilerArtifact('desktop', 'windshare', 'bin', '/tests/windshare.exe', true),
  ]), /did not report/u);
});

test('Linux Nautilus shell extension artifact is selected from Cargo cdylib output', () => {
  const executable = '/target/release/windshare';
  const shell = '/target/release/libwindshare_shell.so';
  assert.equal(desktopArtifacts([
    hostBuild('/target/host/out'), hostArtifact,
    compilerArtifact('desktop', 'windshare', 'bin', executable),
    { ...compilerArtifact('shell', 'windshare_shell', 'cdylib', null), filenames: [
      '/target/release/libwindshare_shell.rlib', shell,
    ] },
  ]).shell, shell);
});
