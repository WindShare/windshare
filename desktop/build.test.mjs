import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { desktopArtifacts } from './build.mjs';
import { identity } from './install/identity.mjs';
import { FALLBACK_DEB_DEPENDS, parseShlibDeps } from './install/linux/build-deb.mjs';
import {
  EXEC_DESKTOP_PLACEHOLDER,
  EXEC_SHELL_PLACEHOLDER,
  desktopEntry,
  dolphinServiceMenu,
  linuxIdentity,
  nautilusScript,
  nemoAction,
  writeDesktopIntegrationFiles,
  writeLinuxTemplates,
} from './install/linux/entries.mjs';

const desktopDir = dirname(fileURLToPath(import.meta.url));

test('development and release installations have distinct identities', () => {
  const development = identity({ version: '0.1.0.1' });
  const release = identity({ channel: 'release', publisher: 'CN=Official Publisher', version: '1.0.0.0' });
  assert.notEqual(development.name, release.name);
  assert.notEqual(development.clsid, release.clsid);
  assert.notEqual(development.publisher, release.publisher);
  for (const options of [{ channel: 'release' }, { channel: 'release', publisher: 'CN=Official Publisher' },
    { channel: 'release', version: '1.0.0.0' }, { version: '1.0.65536.0' }, { architecture: 'ia32' }]) {
    assert.throws(() => identity(options));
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

const hostPackage = 'path+file:///checkout/desktop/crates/windshare-host#0.1.0';
const compilerArtifact = (packageId, name, kind, executable, isTest = false) => ({
  reason: 'compiler-artifact', package_id: packageId,
  target: { name, kind: [kind] }, profile: { test: isTest }, executable,
});
const hostArtifact = compilerArtifact(hostPackage, 'windshare_host', 'lib', null);
const hostBuild = outDir => ({
  reason: 'build-script-executed', package_id: hostPackage, out_dir: outDir,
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

test('Linux channel identities and file manager integration entries stay isolated and valid', async () => {
  const dev = linuxIdentity({ version: '0.1.0' });
  const rel = linuxIdentity({ channel: 'release', version: '1.2.3', architecture: 'arm64' });
  assert.notEqual(dev.appId, rel.appId);
  assert.notEqual(dev.packageName, rel.packageName);
  assert.notEqual(dev.nautilusLibName, rel.nautilusLibName);
  assert.notEqual(dev.serviceMenuName, rel.serviceMenuName);
  assert.notEqual(dev.nemoActionName, rel.nemoActionName);
  assert.equal(rel.debArchitecture, 'arm64');
  assert.equal(rel.multiarch, 'aarch64-linux-gnu');
  assert.throws(() => linuxIdentity({ channel: 'release' }));
  assert.throws(() => linuxIdentity({ version: 'bad version' }));

  const exe = '/opt/Wind Share/windshare';
  const entry = desktopEntry(rel, exe);
  assert.match(entry, /^StartupNotify=true$/mu);
  assert.match(entry, /^StartupWMClass=top\.ourworld\.WindShare$/mu);
  assert.match(entry, /^Exec="\/opt\/Wind Share\/windshare"$/mu);

  const dolphinKf6 = dolphinServiceMenu(rel, exe);
  assert.match(dolphinKf6, /^MimeType=all\/allfiles;inode\/directory;$/mu);
  assert.match(dolphinKf6, /^X-KDE-Priority=TopLevel$/mu);
  assert.doesNotMatch(dolphinKf6, /^X-KDE-ServiceTypes=/mu);
  assert.match(dolphinKf6, /^Exec="\/opt\/Wind Share\/windshare" --file-manager-share %F$/mu);

  const dolphinKf5 = dolphinServiceMenu(rel, exe, { plasma5: true });
  assert.match(dolphinKf5, /^X-KDE-ServiceTypes=KonqPopupMenu\/Plugin$/mu);

  const nemo = nemoAction(rel, exe);
  assert.match(nemo, /^Selection=any$/mu);
  assert.match(nemo, /^Extensions=any;$/mu);
  assert.match(nemo, /^Quote=double$/mu);
  assert.match(nemo, /^Exec="\/opt\/Wind Share\/windshare" --file-manager-share %F$/mu);

  const script = nautilusScript(dev, exe);
  assert.match(script, /NAUTILUS_SCRIPT_SELECTED_FILE_PATHS/u);
  assert.match(script, /--no-markup/u);
  assert.match(script, /exit 1/u);
  assert.match(script, /exec '\/opt\/Wind Share\/windshare' --file-manager-share "\$\{paths\[@\]\}"/u);

  const stage = await mkdtemp(join(tmpdir(), 'windshare-linux-entries-'));
  try {
    await writeLinuxTemplates(stage, rel);
    const appTemplate = await readFile(join(stage, 'templates', 'app.desktop.in'), 'utf8');
    const kf5Template = await readFile(join(stage, 'templates', 'dolphin-kf5.desktop.in'), 'utf8');
    const nemoTemplate = await readFile(join(stage, 'templates', 'nemo.nemo_action.in'), 'utf8');
    const scriptTemplate = await readFile(join(stage, 'templates', 'nautilus-script.sh.in'), 'utf8');
    assert.ok(appTemplate.includes(`Exec=${EXEC_DESKTOP_PLACEHOLDER}`));
    assert.match(kf5Template, /^X-KDE-ServiceTypes=KonqPopupMenu\/Plugin$/mu);
    assert.match(nemoTemplate, /^Quote=double$/mu);
    assert.ok(scriptTemplate.includes(`exec ${EXEC_SHELL_PLACEHOLDER} --file-manager-share`));

    const shareDir = join(stage, 'share');
    await writeDesktopIntegrationFiles(shareDir, rel, '/usr/lib/windshare/windshare');
    assert.ok(existsSync(join(shareDir, 'kio', 'servicemenus', rel.serviceMenuName)));
    assert.ok(existsSync(join(shareDir, 'kservices5', 'ServiceMenus', rel.serviceMenuName)));
    assert.ok(existsSync(join(shareDir, 'nemo', 'actions', rel.nemoActionName)));
  } finally {
    await rm(stage, { recursive: true, force: true });
  }
});

test('Debian shlibdeps parser and fallback cover GPUI Linux runtime libraries', () => {
  assert.equal(
    parseShlibDeps('dpkg-shlibdeps: warning: unused\nshlibs:Depends=libc6 (>= 2.34), libxcb1\n'),
    'libc6 (>= 2.34), libxcb1',
  );
  assert.equal(parseShlibDeps('other=value\n'), null);
  for (const pkg of ['libc6', 'libgcc-s1', 'libvulkan1', 'libfontconfig1', 'libfreetype6',
    'libxkbcommon0', 'libxkbcommon-x11-0', 'libxcb1']) {
    assert.ok(FALLBACK_DEB_DEPENDS.includes(pkg), `missing fallback dependency ${pkg}`);
  }
});

function findPython() {
  for (const cmd of ['python3', 'python']) {
    const check = spawnSync(cmd, ['--version'], { stdio: 'ignore' });
    if (!check.error && check.status === 0) return cmd;
  }
  return null;
}

test('Thunar uca.py preserves system defaults, quotes paths, refuses corrupt XML, and cleans empty overrides', async t => {
  const python = findPython();
  if (!python) {
    t.skip('python not available');
    return;
  }
  const script = join(desktopDir, 'install', 'linux', 'thunar-uca.py');
  const root = await mkdtemp(join(tmpdir(), 'windshare-thunar-'));
  try {
    const sysXdg = join(root, 'etc-xdg');
    const sysThunar = join(sysXdg, 'Thunar');
    await mkdir(sysThunar, { recursive: true });
    await writeFile(join(sysThunar, 'uca.xml'), [
      '<?xml version="1.0" encoding="UTF-8"?>',
      '<actions>',
      '  <action>',
      '    <name>Open Terminal Here</name>',
      '    <unique-id>default-terminal-1</unique-id>',
      '    <command>exo-open --working-directory %f --launch TerminalEmulator</command>',
      '  </action>',
      '</actions>',
      '',
    ].join('\n'));

    const userUca = join(root, 'user-config', 'Thunar', 'uca.xml');
    const env = { ...process.env, XDG_CONFIG_DIRS: sysXdg };
    const exePath = '/home/alice/My Apps/windshare';

    let run = spawnSync(python, [
      script, 'install', userUca, 'windshare-share-selection',
      'Share with WindShare', 'top.ourworld.WindShare', exePath,
    ], { env, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    const installed = await readFile(userUca, 'utf8');
    assert.match(installed, /Open Terminal Here/u);
    assert.match(installed, /windshare-share-selection/u);
    assert.match(installed, /<startup-notify\s*\/>/u);
    assert.match(installed, /'\/home\/alice\/My Apps\/windshare' --file-manager-share %F/u);

    // Re-install replaces WindShare without duplicating either entry.
    run = spawnSync(python, [
      script, 'install', userUca, 'windshare-share-selection',
      '用 WindShare 分享', 'top.ourworld.WindShare', exePath,
    ], { env, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    const updated = await readFile(userUca, 'utf8');
    assert.equal(updated.match(/<action>/gu)?.length, 2);
    assert.match(updated, /用 WindShare 分享/u);

    // Removing WindShare keeps the seeded system default intact.
    run = spawnSync(python, [script, 'remove', userUca, 'windshare-share-selection'], { env, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    const afterRemove = await readFile(userUca, 'utf8');
    assert.match(afterRemove, /Open Terminal Here/u);
    assert.doesNotMatch(afterRemove, /windshare-share-selection/u);

    // When WindShare was the sole entry in uca.xml, removing it deletes the empty override file.
    const soloUca = join(root, 'solo-config', 'Thunar', 'uca.xml');
    const emptyXdgEnv = { ...process.env, XDG_CONFIG_DIRS: join(root, 'no-sys-xdg') };
    run = spawnSync(python, [
      script, 'install', soloUca, 'windshare-share-selection',
      'Share with WindShare', 'top.ourworld.WindShare', '/usr/lib/windshare/windshare',
    ], { env: emptyXdgEnv, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    assert.ok(existsSync(soloUca));
    run = spawnSync(python, [script, 'remove', soloUca, 'windshare-share-selection'], { env: emptyXdgEnv, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    assert.equal(existsSync(soloUca), false);

    // Malformed user XML is never silently clobbered.
    const brokenUca = join(root, 'broken', 'uca.xml');
    await mkdir(dirname(brokenUca), { recursive: true });
    const brokenContent = '<actions><action><name>Unclosed';
    await writeFile(brokenUca, brokenContent);
    run = spawnSync(python, [
      script, 'install', brokenUca, 'windshare-share-selection',
      'Share with WindShare', 'top.ourworld.WindShare', '/usr/lib/windshare/windshare',
    ], { env, encoding: 'utf8' });
    assert.notEqual(run.status, 0);
    assert.equal(await readFile(brokenUca, 'utf8'), brokenContent);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});
