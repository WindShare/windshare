import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { chmod, copyFile, lstat, mkdir, mkdtemp, readFile, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { desktopArtifacts } from './build.mjs';
import { identity } from './install/identity.mjs';
import { FALLBACK_DEB_DEPENDS, debPostinstScript, parseShlibDeps } from './install/linux/build-deb.mjs';
import {
  DOLPHIN_LOCAL_PROTOCOLS,
  EXEC_DESKTOP_PLACEHOLDER,
  EXEC_SHELL_PLACEHOLDER,
  LINUX_ICON_SIZES,
  desktopEntry,
  dolphinServiceMenu,
  linuxIdentity,
  nautilusScript,
  nemoAction,
  quoteDesktopArg,
  shadowCheckScript,
  systemInstallShadowPaths,
  userInstallShadowPaths,
  warnShadowingSystemInstallSh,
  warnShadowingUserInstallSh,
  writeDesktopIntegrationFiles,
  writeLinuxMeta,
  writeLinuxTemplates,
} from './install/linux/entries.mjs';
import {
  MACOS_DOCUMENT_CONTENT_TYPES,
  MACOS_DOCUMENT_HANDLER_RANK,
  MACOS_DOCUMENT_TYPE_ROLE,
  MACOS_SERVICE_SELECTOR,
  MACOS_SERVICE_SEND_FILE_TYPES,
  MACOS_SERVICE_SEND_TYPES,
  appInfoPlist,
  macosIdentity,
  servicesMenuStrings,
  writeMacosMeta,
} from './install/macos/entries.mjs';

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

  assert.equal(quoteDesktopArg('/usr/lib/windshare/windshare'), '/usr/lib/windshare/windshare');
  assert.equal(quoteDesktopArg('/opt/100%dev/windshare'), '/opt/100%%dev/windshare');
  assert.equal(quoteDesktopArg('/opt/Wind 100% Share/windshare'), '"/opt/Wind 100%% Share/windshare"');

  const exe = '/opt/Wind Share/windshare';
  const entry = desktopEntry(rel, exe);
  assert.match(entry, /^StartupNotify=true$/mu);
  assert.match(entry, /^StartupWMClass=top\.ourworld\.WindShare$/mu);
  assert.match(entry, /^Exec="\/opt\/Wind Share\/windshare"$/mu);

  const dolphinKf6 = dolphinServiceMenu(rel, exe);
  assert.match(dolphinKf6, /^MimeType=all\/allfiles;inode\/directory;$/mu);
  assert.equal(DOLPHIN_LOCAL_PROTOCOLS, 'file,recentlyused,desktop');
  assert.match(dolphinKf6, /^X-KDE-Protocols=file,recentlyused,desktop$/mu);
  assert.match(dolphinKf6, /^X-KDE-Priority=TopLevel$/mu);
  assert.doesNotMatch(dolphinKf6, /^X-KDE-ServiceTypes=/mu);
  assert.match(dolphinKf6, /^Exec="\/opt\/Wind Share\/windshare" --file-manager-share %F$/mu);
  assert.match(
    dolphinServiceMenu(rel, '/opt/100%dev/windshare'),
    /^Exec=\/opt\/100%%dev\/windshare --file-manager-share %F$/mu,
  );

  const dolphinKf5 = dolphinServiceMenu(rel, exe, { plasma5: true });
  assert.match(dolphinKf5, /^X-KDE-ServiceTypes=KonqPopupMenu\/Plugin$/mu);
  assert.match(dolphinKf5, /^X-KDE-Protocols=file,recentlyused,desktop$/mu);

  const nemo = nemoAction(rel, exe);
  assert.match(nemo, /^Selection=any$/mu);
  assert.match(nemo, /^Extensions=any;$/mu);
  assert.match(nemo, /^Quote=double$/mu);
  assert.match(nemo, /^Exec="\/opt\/Wind Share\/windshare" --file-manager-share %F$/mu);

  const script = nautilusScript(dev, exe);
  assert.match(script, /NAUTILUS_SCRIPT_SELECTED_FILE_PATHS/u);
  assert.match(script, /NAUTILUS_SCRIPT_SELECTED_URIS/u);
  assert.doesNotMatch(script, /--no-wrap/u);
  assert.match(script, /--no-markup/u);
  assert.match(script, /exit 1/u);
  assert.match(script, /exec '\/opt\/Wind Share\/windshare' --file-manager-share "\$\{paths\[@\]\}"/u);

  const stage = await mkdtemp(join(tmpdir(), 'windshare-linux-entries-'));
  try {
    await writeLinuxMeta(stage, rel);
    const meta = await readFile(join(stage, 'install-meta.sh'), 'utf8');
    assert.deepEqual(LINUX_ICON_SIZES, ['16x16', '24x24', '32x32', '48x48', '128x128', '256x256']);
    assert.match(meta, /^ICON_SIZES=\('16x16' '24x24' '32x32' '48x48' '128x128' '256x256'\)$/mu);

    await writeLinuxTemplates(stage, rel);
    const appTemplate = await readFile(join(stage, 'templates', 'app.desktop.in'), 'utf8');
    const kf6Template = await readFile(join(stage, 'templates', 'dolphin-kf6.desktop.in'), 'utf8');
    const kf5Template = await readFile(join(stage, 'templates', 'dolphin-kf5.desktop.in'), 'utf8');
    const nemoTemplate = await readFile(join(stage, 'templates', 'nemo.nemo_action.in'), 'utf8');
    const scriptTemplate = await readFile(join(stage, 'templates', 'nautilus-script.sh.in'), 'utf8');
    const shadowTemplate = await readFile(join(stage, 'templates', 'shadow-check.sh'), 'utf8');
    assert.ok(appTemplate.includes(`Exec=${EXEC_DESKTOP_PLACEHOLDER}`));
    assert.match(kf6Template, /^X-KDE-Protocols=file,recentlyused,desktop$/mu);
    assert.match(kf5Template, /^X-KDE-ServiceTypes=KonqPopupMenu\/Plugin$/mu);
    assert.match(kf5Template, /^X-KDE-Protocols=file,recentlyused,desktop$/mu);
    assert.match(nemoTemplate, /^Quote=double$/mu);
    assert.ok(scriptTemplate.includes(`exec ${EXEC_SHELL_PLACEHOLDER} --file-manager-share`));
    assert.equal(shadowTemplate, shadowCheckScript(rel));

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

test('Unified shadow checks cover deb postinst and install.sh without eval or variable leakage', async () => {
  for (const id of [
    linuxIdentity({ channel: 'release', version: '1.2.3' }),
    linuxIdentity({ channel: 'development', version: '0.1.0' }),
  ]) {
    const userWarnFn = warnShadowingUserInstallSh(id);
    const systemWarnFn = warnShadowingSystemInstallSh(id);
    const shadowScript = shadowCheckScript(id);
    const postinst = debPostinstScript(id);

    assert.ok(postinst.startsWith('#!/bin/sh\nset -e\n'));
    assert.doesNotMatch(postinst, /\beval\b/u);
    assert.doesNotMatch(shadowScript, /\beval\b/u);
    assert.ok(postinst.includes(userWarnFn), 'postinst must reuse entries.mjs warn_shadowing_user_install');
    assert.ok(shadowScript.includes(userWarnFn));
    assert.ok(shadowScript.includes(systemWarnFn));
    assert.match(postinst, /warn_shadowing_user_install \|\| true/u);

    const userShadow = userInstallShadowPaths(id);
    assert.ok(postinst.includes(`'${userShadow.appDir}'`));
    for (const relFile of userShadow.files) {
      assert.ok(postinst.includes(`'${relFile}'`), `missing user shadow path ${relFile}`);
    }
    const systemShadow = systemInstallShadowPaths(id);
    assert.ok(systemWarnFn.includes(`'${systemShadow.appDir}'`));
    assert.ok(systemWarnFn.includes(`'${systemShadow.executable}'`));
    for (const relFile of systemShadow.files) {
      assert.ok(systemWarnFn.includes(`'${relFile}'`), `missing system shadow path ${relFile}`);
    }
  }

  const installSh = await readFile(join(desktopDir, 'install', 'linux', 'install.sh'), 'utf8');
  assert.doesNotMatch(installSh, /\beval\b/u);
  assert.match(installSh, /^source "\$SCRIPT_DIR\/templates\/shadow-check\.sh"$/mu);
  assert.doesNotMatch(installSh, /^warn_shadowing_user_install\(\)/mu);
  assert.match(installSh, /warn_shadowing_user_install \|\| true/u);
  assert.match(installSh, /warn_shadowing_system_install "" "\$\{NAUTILUS_EXT_DIR\}\/\$\{NAUTILUS_LIB_NAME\}" \|\| true/u);

  if (process.platform !== 'linux') {
    return;
  }

  const devId = linuxIdentity({ channel: 'development', version: '0.1.0' });
  const relId = linuxIdentity({ channel: 'release', version: '1.2.3' });
  const root = await mkdtemp(join(tmpdir(), 'windshare-shadow-check-'));
  try {
    const postinstPath = join(root, 'postinst');
    await writeFile(postinstPath, debPostinstScript(devId));
    await chmod(postinstPath, 0o755);

    const devShadowPath = join(root, 'shadow-dev.sh');
    const relShadowPath = join(root, 'shadow-rel.sh');
    await writeFile(devShadowPath, shadowCheckScript(devId));
    await writeFile(relShadowPath, shadowCheckScript(relId));

    const fakeBin = join(root, 'bin');
    const aliceHome = join(root, 'home', 'alice');
    await mkdir(fakeBin, { recursive: true });
    await mkdir(aliceHome, { recursive: true });
    for (const noop of ['update-desktop-database', 'gtk-update-icon-cache']) {
      const noopPath = join(fakeBin, noop);
      await writeFile(noopPath, '#!/bin/sh\nexit 0\n');
      await chmod(noopPath, 0o755);
    }
    const getentStub = join(fakeBin, 'getent');
    await writeFile(getentStub, [
      '#!/bin/sh',
      'if [ "$1" = "passwd" ] && [ "$2" = "alice" ]; then',
      `  printf 'alice:x:1000:1000:Alice:%s:/bin/sh\\n' '${aliceHome}'`,
      '  exit 0',
      'fi',
      'exit 2',
      '',
    ].join('\n'));
    await chmod(getentStub, 0o755);

    const runPostinst = (arg, sudoUser) => {
      const env = { ...process.env, PATH: `${fakeBin}:${process.env.PATH ?? '/usr/bin:/bin'}` };
      if (sudoUser === undefined) delete env.SUDO_USER;
      else env.SUDO_USER = sudoUser;
      return spawnSync('sh', [postinstPath, arg], { env, encoding: 'utf8' });
    };

    // Clean home and unsafe SUDO_USER values produce no shadowing warning.
    for (const user of [undefined, 'root', '-alice', 'alice:bob', 'alice']) {
      const res = runPostinst('configure', user);
      assert.equal(res.status, 0, res.stderr);
      assert.equal(res.stderr, '');
    }

    // Stale user-level menu/script without uninstall.sh prints fallback cleanup guidance.
    const staleScript = join(aliceHome, '.local', 'share', 'nautilus', 'scripts', devId.scriptName);
    await mkdir(dirname(staleScript), { recursive: true });
    await writeFile(staleScript, '#!/bin/sh\n');
    let res = runPostinst('configure', 'alice');
    assert.equal(res.status, 0, res.stderr);
    assert.match(res.stderr, /will shadow the system install/u);
    assert.match(res.stderr, /Remove stale WindShare entries/u);

    // Non-configure maintainer phases remain silent even when shadowed.
    res = runPostinst('abort-upgrade', 'alice');
    assert.equal(res.status, 0, res.stderr);
    assert.equal(res.stderr, '');

    // Full user install with executable uninstall.sh points directly to uninstall.sh --user.
    const userAppDir = join(aliceHome, '.local', 'lib', 'windshare', devId.channel);
    await mkdir(userAppDir, { recursive: true });
    const uninstallPath = join(userAppDir, 'uninstall.sh');
    await writeFile(uninstallPath, '#!/bin/sh\n');
    await chmod(uninstallPath, 0o755);
    res = runPostinst('configure', 'alice');
    assert.equal(res.status, 0, res.stderr);
    assert.match(res.stderr, /will shadow the system install/u);
    assert.ok(res.stderr.includes(`${uninstallPath} --user`));

    // Verify the shared shadow-check.sh runs cleanly under both POSIX `sh` and strict `bash`,
    // matching postinst behavior without leaking helper variables into caller scope.
    for (const [shell, prefix] of [
      ['sh', 'set -eu; '],
      ['bash', 'set -euo pipefail; '],
    ]) {
      const env = {
        ...process.env,
        HOME: aliceHome,
        SUDO_USER: 'alice',
        PATH: `${fakeBin}:${process.env.PATH ?? '/usr/bin:/bin'}`,
      };
      const userCheck = spawnSync(shell, [
        '-c',
        `${prefix}. "$1"; shadowed=keep; user_home=keep; warn_shadowing_user_install; printf '%s:%s' "$shadowed" "$user_home"`,
        '--',
        devShadowPath,
      ], { env, encoding: 'utf8' });
      assert.equal(userCheck.status, 0, userCheck.stderr);
      assert.equal(userCheck.stdout, 'keep:keep');
      assert.match(userCheck.stderr, /will shadow the system install/u);
      assert.ok(userCheck.stderr.includes(`${uninstallPath} --user`));

      // Clean system root stays silent.
      const sysRoot = join(root, `sys-${shell}`);
      await mkdir(sysRoot, { recursive: true });
      const runSysCheck = (scriptPath, extraExt = '') => spawnSync(shell, [
        '-c',
        `${prefix}. "$1"; shadowed=keep; sys_root=keep; warn_shadowing_system_install "$2" "$3"; printf '%s:%s' "$shadowed" "$sys_root"`,
        '--',
        scriptPath,
        sysRoot,
        extraExt,
      ], { env, encoding: 'utf8' });

      let sysRes = runSysCheck(relShadowPath);
      assert.equal(sysRes.status, 0, sysRes.stderr);
      assert.equal(sysRes.stdout, 'keep:keep');
      assert.equal(sysRes.stderr, '');

      // Opposite-channel system install (development) must not trigger a release warning.
      const devSysExec = join(sysRoot, systemInstallShadowPaths(devId).executable);
      await mkdir(dirname(devSysExec), { recursive: true });
      await writeFile(devSysExec, '#!/bin/sh\n');
      sysRes = runSysCheck(relShadowPath);
      assert.equal(sysRes.status, 0, sysRes.stderr);
      assert.equal(sysRes.stderr, '');

      // Stale system desktop entry triggers reverse shadow warning with package removal hint.
      const relSysDesktop = join(sysRoot, 'usr', 'share', 'applications', `${relId.appId}.desktop`);
      await mkdir(dirname(relSysDesktop), { recursive: true });
      await writeFile(relSysDesktop, '[Desktop Entry]\n');
      sysRes = runSysCheck(relShadowPath);
      assert.equal(sysRes.status, 0, sysRes.stderr);
      assert.equal(sysRes.stdout, 'keep:keep');
      assert.match(sysRes.stderr, /system-wide WindShare \(release\) installation exists and will be shadowed by this user install/u);
      assert.ok(sysRes.stderr.includes(`sudo apt remove ${relId.packageName}`));
      assert.ok(sysRes.stderr.includes(`${join(aliceHome, '.local', 'lib', 'windshare', relId.channel, 'uninstall.sh')} --user`));

      // System tarball install with executable uninstall.sh points to `uninstall.sh --system`.
      const relSysUninstall = join(sysRoot, systemInstallShadowPaths(relId).appDir, 'uninstall.sh');
      await mkdir(dirname(relSysUninstall), { recursive: true });
      await writeFile(relSysUninstall, '#!/bin/sh\n');
      await chmod(relSysUninstall, 0o755);
      sysRes = runSysCheck(relShadowPath);
      assert.equal(sysRes.status, 0, sysRes.stderr);
      assert.ok(sysRes.stderr.includes(`sudo /usr/lib/${relId.installSubdir}/uninstall.sh --system`));

      // Custom pkg-config Nautilus extension path also triggers the reverse warning.
      const customExtRoot = join(root, `clean-sys-${shell}`);
      const customNautilusExt = join(root, `custom-nautilus-${shell}`, relId.nautilusLibName);
      await mkdir(customExtRoot, { recursive: true });
      await mkdir(dirname(customNautilusExt), { recursive: true });
      await writeFile(customNautilusExt, 'elf');
      sysRes = spawnSync(shell, [
        '-c',
        `${prefix}. "$1"; warn_shadowing_system_install "$2" "$3"`,
        '--',
        relShadowPath,
        customExtRoot,
        customNautilusExt,
      ], { env, encoding: 'utf8' });
      assert.equal(sysRes.status, 0, sysRes.stderr);
      assert.match(sysRes.stderr, /system-wide WindShare \(release\) installation exists and will be shadowed/u);
    }
  } finally {
    await rm(root, { recursive: true, force: true });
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

    // Paths containing `%` must double `%` so Thunar never expands `%d`/`%f` field codes.
    const percentUca = join(root, 'percent-config', 'Thunar', 'uca.xml');
    run = spawnSync(python, [
      script, 'install', percentUca, 'windshare-share-selection',
      'Share with WindShare', 'top.ourworld.WindShare', '/home/100%dev/windshare',
    ], { env: emptyXdgEnv, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    assert.match(await readFile(percentUca, 'utf8'), /<command>\/home\/100%%dev\/windshare --file-manager-share %F<\/command>/u);

    run = spawnSync(python, [
      script, 'install', percentUca, 'windshare-share-selection',
      'Share with WindShare', 'top.ourworld.WindShare', '/home/alice/100%dev Apps/windshare',
    ], { env: emptyXdgEnv, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    assert.match(await readFile(percentUca, 'utf8'), /<command>'\/home\/alice\/100%%dev Apps\/windshare' --file-manager-share %F<\/command>/u);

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

test('Linux install.sh and uninstall.sh preserve unrelated hicolor modes and install KDE Plasma 5 & 6 menus', async t => {
  if (process.platform !== 'linux') {
    t.skip('Linux installer execution requires Linux POSIX permissions');
    return;
  }
  const id = linuxIdentity({ channel: 'release', version: '1.2.3' });
  const root = await mkdtemp(join(tmpdir(), 'windshare-linux-install-'));
  try {
    const staging = join(root, 'staging');
    await writeLinuxMeta(staging, id);
    await writeLinuxTemplates(staging, id);
    for (const script of ['install.sh', 'uninstall.sh', 'thunar-uca.py']) {
      const dst = join(staging, script);
      await copyFile(join(desktopDir, 'install', 'linux', script), dst);
      await chmod(dst, 0o755);
    }
    for (const file of ['windshare', 'libwindshare_host.so', 'libwindshare_shell.so', 'LICENSE', 'README.txt']) {
      await writeFile(join(staging, file), `fixture:${file}\n`);
    }
    for (const size of LINUX_ICON_SIZES) {
      const dir = join(staging, 'icons', 'hicolor', size, 'apps');
      await mkdir(dir, { recursive: true });
      const iconPath = join(dir, `${id.appId}.png`);
      await writeFile(iconPath, `png:${size}`);
      await chmod(iconPath, 0o600);
    }
    const scalableDir = join(staging, 'icons', 'hicolor', 'scalable', 'apps');
    await mkdir(scalableDir, { recursive: true });
    const svgPath = join(scalableDir, `${id.appId}.svg`);
    await writeFile(svgPath, '<svg/>');
    await chmod(svgPath, 0o600);

    // System mode: install only WindShare's 7 icons with 0644 and leave unrelated hicolor directories untouched.
    const destdir = join(root, 'destdir');
    const unrelatedDir = join(destdir, 'usr', 'share', 'icons', 'hicolor', 'unrelated');
    const existingAppsDir = join(destdir, 'usr', 'share', 'icons', 'hicolor', '16x16', 'apps');
    await mkdir(unrelatedDir, { recursive: true });
    await mkdir(existingAppsDir, { recursive: true });
    const unrelatedIcon = join(existingAppsDir, 'other-app.png');
    await writeFile(unrelatedIcon, 'other');
    await chmod(unrelatedIcon, 0o600);
    await chmod(unrelatedDir, 0o750);
    await chmod(existingAppsDir, 0o700);

    let run = spawnSync('bash', [join(staging, 'install.sh'), '--system'], {
      env: { ...process.env, DESTDIR: destdir },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.equal((await stat(unrelatedDir)).mode & 0o777, 0o750);
    assert.equal((await stat(existingAppsDir)).mode & 0o777, 0o700);
    assert.equal((await stat(unrelatedIcon)).mode & 0o777, 0o600);

    for (const size of LINUX_ICON_SIZES) {
      const installedIcon = join(destdir, 'usr', 'share', 'icons', 'hicolor', size, 'apps', `${id.appId}.png`);
      assert.equal((await stat(installedIcon)).mode & 0o777, 0o644);
    }
    assert.equal(
      (await stat(join(destdir, 'usr', 'share', 'icons', 'hicolor', 'scalable', 'apps', `${id.appId}.svg`))).mode & 0o777,
      0o644,
    );

    const sysKf6 = join(destdir, 'usr', 'share', 'kio', 'servicemenus', id.serviceMenuName);
    const sysKf5 = join(destdir, 'usr', 'share', 'kservices5', 'ServiceMenus', id.serviceMenuName);
    assert.equal((await stat(sysKf6)).mode & 0o777, 0o644);
    assert.equal((await stat(sysKf5)).mode & 0o777, 0o644);
    assert.match(await readFile(sysKf6, 'utf8'), /^Exec=\/usr\/lib\/windshare\/windshare --file-manager-share %F$/mu);

    run = spawnSync('bash', [join(destdir, 'usr', 'lib', id.installSubdir, 'uninstall.sh'), '--system'], {
      env: { ...process.env, DESTDIR: destdir },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.equal(existsSync(sysKf6), false);
    assert.equal(existsSync(sysKf5), false);
    assert.equal(existsSync(join(destdir, 'usr', 'share', 'icons', 'hicolor', '256x256', 'apps', `${id.appId}.png`)), false);
    assert.equal(existsSync(unrelatedIcon), true);

    // User mode: create both Plasma 6 and Plasma 5 menus even when ~/.local/share/kservices5/ServiceMenus does not exist,
    // and mark user-owned KDE service menus executable so KDesktopFile::isAuthorizedDesktopFile trusts them.
    const home = join(root, 'home 100%dev');
    const xdgData = join(root, 'xdg-data');
    const xdgConfig = join(root, 'xdg-config');
    await mkdir(home, { recursive: true });
    await mkdir(xdgData, { recursive: true });
    await mkdir(xdgConfig, { recursive: true });

    // A malformed user Thunar uca.xml must warn and preserve the file without aborting the install.
    const hasPython3 = spawnSync('python3', ['--version'], { stdio: 'ignore' }).status === 0;
    const thunarUca = join(xdgConfig, 'Thunar', 'uca.xml');
    const brokenUcaContent = '<actions><action><name>Unclosed';
    if (hasPython3) {
      await mkdir(dirname(thunarUca), { recursive: true });
      await writeFile(thunarUca, brokenUcaContent);
    }

    run = spawnSync('bash', [join(staging, 'install.sh'), '--user'], {
      env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData, XDG_CONFIG_HOME: xdgConfig },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.match(run.stdout, /WindShare \(release\) installed to/u);
    if (hasPython3) {
      assert.match(run.stderr, /Warning: skipped XFCE Thunar integration/u);
      assert.ok(run.stderr.includes(thunarUca));
      assert.equal(await readFile(thunarUca, 'utf8'), brokenUcaContent);

      // Once uca.xml is valid again, re-running install.sh updates Thunar with `%%`-escaped paths.
      await writeFile(thunarUca, '<?xml version="1.0" encoding="UTF-8"?>\n<actions/>\n');
      run = spawnSync('bash', [join(staging, 'install.sh'), '--user'], {
        env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData, XDG_CONFIG_HOME: xdgConfig },
        encoding: 'utf8',
      });
      assert.equal(run.status, 0, run.stderr);
      const expectedThunarExe = `'${join(home, '.local', 'lib', 'windshare', id.channel, 'windshare').replaceAll('%', '%%')}'`;
      assert.ok((await readFile(thunarUca, 'utf8')).includes(`<command>${expectedThunarExe} --file-manager-share %F</command>`));
    }

    const userKf6 = join(xdgData, 'kio', 'servicemenus', id.serviceMenuName);
    const userKf5 = join(xdgData, 'kservices5', 'ServiceMenus', id.serviceMenuName);
    const userDesktop = join(xdgData, 'applications', `${id.appId}.desktop`);
    const escapedUserExe = `"${join(home, '.local', 'lib', 'windshare', id.channel, 'windshare').replaceAll('%', '%%')}"`;
    assert.equal((await stat(userKf6)).mode & 0o777, 0o755);
    assert.equal((await stat(userKf5)).mode & 0o777, 0o755);
    assert.ok((await readFile(userDesktop, 'utf8')).includes(`Exec=${escapedUserExe}\n`));
    assert.ok((await readFile(userKf6, 'utf8')).includes(`Exec=${escapedUserExe} --file-manager-share %F\n`));
    assert.match(await readFile(userKf5, 'utf8'), /^X-KDE-ServiceTypes=KonqPopupMenu\/Plugin$/mu);
    assert.equal((await stat(userDesktop)).mode & 0o777, 0o644);
    assert.equal((await stat(join(xdgData, 'nemo', 'actions', id.nemoActionName))).mode & 0o777, 0o644);
    for (const size of LINUX_ICON_SIZES) {
      assert.equal(
        (await stat(join(xdgData, 'icons', 'hicolor', size, 'apps', `${id.appId}.png`))).mode & 0o777,
        0o644,
      );
    }
    assert.equal(
      (await stat(join(xdgData, 'icons', 'hicolor', 'scalable', 'apps', `${id.appId}.svg`))).mode & 0o777,
      0o644,
    );

    run = spawnSync('bash', [join(home, '.local', 'lib', 'windshare', id.channel, 'uninstall.sh'), '--user'], {
      env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData, XDG_CONFIG_HOME: xdgConfig },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.equal(existsSync(userKf6), false);
    assert.equal(existsSync(userKf5), false);
    assert.equal(existsSync(join(xdgData, 'icons', 'hicolor', 'scalable', 'apps', `${id.appId}.svg`)), false);

    // Reverse shadow check in `install.sh --user`: when a matching-channel system Nautilus
    // extension exists, skip the script fallback and warn on stderr without failing.
    const fakePkgBin = join(root, 'fake-pkg-bin');
    const fakeNautilusExtDir = join(root, 'fake-nautilus-ext');
    await mkdir(fakePkgBin, { recursive: true });
    await mkdir(fakeNautilusExtDir, { recursive: true });
    await writeFile(join(fakeNautilusExtDir, id.nautilusLibName), 'elf');
    const pkgConfigStub = join(fakePkgBin, 'pkg-config');
    await writeFile(pkgConfigStub, [
      '#!/bin/sh',
      `printf '%s\\n' '${fakeNautilusExtDir}'`,
      '',
    ].join('\n'));
    await chmod(pkgConfigStub, 0o755);

    if (hasPython3) {
      await writeFile(thunarUca, '<?xml version="1.0" encoding="UTF-8"?>\n<actions/>\n');
    }
    run = spawnSync('bash', [join(staging, 'install.sh'), '--user'], {
      env: {
        ...process.env,
        HOME: home,
        XDG_DATA_HOME: xdgData,
        XDG_CONFIG_HOME: xdgConfig,
        PATH: `${fakePkgBin}:${process.env.PATH ?? '/usr/bin:/bin'}`,
      },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.equal(existsSync(join(xdgData, 'nautilus', 'scripts', id.scriptName)), false);
    assert.match(run.stderr, /system-wide WindShare \(release\) installation exists and will be shadowed/u);

    // `uninstall.sh --user` must fall back to `$SCRIPT_DIR/thunar-uca.py` when `$TARGET_APP_DIR`
    // is already missing or incomplete so Thunar custom actions are not left behind.
    if (hasPython3) {
      assert.ok((await readFile(thunarUca, 'utf8')).includes(id.thunarUniqueId));
      await rm(join(home, '.local', 'lib', 'windshare', id.channel), { recursive: true, force: true });
      run = spawnSync('bash', [join(staging, 'uninstall.sh'), '--user'], {
        env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData, XDG_CONFIG_HOME: xdgConfig },
        encoding: 'utf8',
      });
      assert.equal(run.status, 0, run.stderr);
      assert.equal(existsSync(thunarUca), false);
    }
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test('Nautilus script ignores positional args when Nautilus supplies only non-local URIs', async t => {
  if (process.platform !== 'linux') {
    t.skip('Nautilus script execution requires Linux bash');
    return;
  }
  const id = linuxIdentity({ channel: 'development', version: '0.1.0' });
  const root = await mkdtemp(join(tmpdir(), 'windshare-nautilus-script-'));
  try {
    const fakeBin = join(root, 'bin');
    await mkdir(fakeBin, { recursive: true });
    const invokedLog = join(root, 'windshare-args.txt');
    const zenityLog = join(root, 'zenity-args.txt');
    const fakeWindshare = join(fakeBin, 'windshare');
    await writeFile(fakeWindshare, `#!/bin/sh\nprintf '%s\\n' "$@" > '${invokedLog}'\n`);
    await chmod(fakeWindshare, 0o755);
    const fakeZenity = join(fakeBin, 'zenity');
    await writeFile(fakeZenity, `#!/bin/sh\nprintf '%s\\n' "$@" > '${zenityLog}'\n`);
    await chmod(fakeZenity, 0o755);

    const scriptPath = join(root, 'share.sh');
    await writeFile(scriptPath, nautilusScript(id, fakeWindshare));
    await chmod(scriptPath, 0o755);

    const baseEnv = {
      PATH: `${fakeBin}:${process.env.PATH ?? '/usr/bin:/bin'}`,
      HOME: root,
    };

    // Non-local Nautilus selection: SELECTED_FILE_PATHS is empty while SELECTED_URIS is non-empty,
    // so bogus positional args (e.g. remote/recent relative names) must not reach windshare.
    let res = spawnSync('bash', [scriptPath, 'synthetic-recent-id'], {
      env: {
        ...baseEnv,
        NAUTILUS_SCRIPT_SELECTED_FILE_PATHS: '',
        NAUTILUS_SCRIPT_SELECTED_URIS: 'recent:///synthetic-recent-id\n',
      },
      encoding: 'utf8',
    });
    assert.equal(res.status, 1);
    assert.equal(existsSync(invokedLog), false);
    const zenityArgs = (await readFile(zenityLog, 'utf8')).trim().split('\n');
    assert.ok(zenityArgs.includes('--error'));
    assert.ok(zenityArgs.includes('--no-markup'));
    assert.ok(!zenityArgs.includes('--no-wrap'));

    // Normal Nautilus local selection forwards SELECTED_FILE_PATHS.
    res = spawnSync('bash', [scriptPath, 'ignored-basename'], {
      env: {
        ...baseEnv,
        NAUTILUS_SCRIPT_SELECTED_FILE_PATHS: '/tmp/a file.txt\n/tmp/b.txt\n',
        NAUTILUS_SCRIPT_SELECTED_URIS: 'file:///tmp/a%20file.txt\nfile:///tmp/b.txt\n',
      },
      encoding: 'utf8',
    });
    assert.equal(res.status, 0, res.stderr);
    assert.deepEqual(
      (await readFile(invokedLog, 'utf8')).trim().split('\n'),
      ['--file-manager-share', '/tmp/a file.txt', '/tmp/b.txt'],
    );

    // Manual invocation outside Nautilus (no NAUTILUS_SCRIPT_* vars) keeps positional "$@" fallback.
    res = spawnSync('bash', [scriptPath, '/tmp/manual.txt'], {
      env: baseEnv,
      encoding: 'utf8',
    });
    assert.equal(res.status, 0, res.stderr);
    assert.deepEqual(
      (await readFile(invokedLog, 'utf8')).trim().split('\n'),
      ['--file-manager-share', '/tmp/manual.txt'],
    );
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

function decodeXmlEntities(value) {
  return value
    .replaceAll('&apos;', "'")
    .replaceAll('&quot;', '"')
    .replaceAll('&gt;', '>')
    .replaceAll('&lt;', '<')
    .replaceAll('&amp;', '&');
}

function parsePlistXml(xmlText) {
  const body = xmlText.match(/<plist\b[^>]*>([\s\S]*?)<\/plist>/u);
  assert.ok(body, 'Expected <plist> root element');
  const tokens = [...body[1].matchAll(/<\/?[a-zA-Z]+(?:\s*\/)?>|[^<]+/gu)]
    .map(match => match[0])
    .filter(token => token.startsWith('<') || token.trim().length > 0);
  let pos = 0;
  function readValue() {
    const tag = tokens[pos++];
    if (tag === '<true/>') return true;
    if (tag === '<false/>') return false;
    if (tag === '<dict/>') return {};
    if (tag === '<array/>') return [];
    if (tag === '<string>') {
      const text = tokens[pos] === '</string>' ? '' : decodeXmlEntities(tokens[pos++]);
      assert.equal(tokens[pos++], '</string>');
      return text;
    }
    if (tag === '<array>') {
      const items = [];
      while (pos < tokens.length && tokens[pos] !== '</array>') items.push(readValue());
      assert.equal(tokens[pos++], '</array>');
      return items;
    }
    if (tag === '<dict>') {
      const dict = {};
      while (pos < tokens.length && tokens[pos] !== '</dict>') {
        assert.equal(tokens[pos++], '<key>');
        const key = decodeXmlEntities(tokens[pos++]);
        assert.equal(tokens[pos++], '</key>');
        dict[key] = readValue();
      }
      assert.equal(tokens[pos++], '</dict>');
      return dict;
    }
    throw new Error(`Unexpected plist token: ${tag}`);
  }
  const value = readValue();
  assert.equal(pos, tokens.length, 'Unexpected trailing plist tokens');
  return value;
}

test('macOS channel identities, Info.plist, and localized strings stay isolated and valid', async () => {
  const dev = macosIdentity({ version: '0.1.0' });
  const rel = macosIdentity({ channel: 'release', version: 'v1.2.3', architecture: 'x64' });
  assert.equal(rel.version, '1.2.3');
  assert.equal(rel.bundleVersion, '1.2.3');
  assert.notEqual(dev.bundleId, rel.bundleId);
  assert.notEqual(dev.appName, rel.appName);
  assert.notEqual(dev.bundleName, rel.bundleName);
  assert.notEqual(dev.binName, rel.binName);
  assert.equal(dev.appName, `${dev.bundleName}.app`);
  assert.equal(rel.appName, `${rel.bundleName}.app`);

  for (const invalid of [
    { channel: 'unknown' },
    { channel: 'release' },
    { architecture: 'ia32' },
    { version: '1.2-beta' },
  ]) {
    assert.throws(() => macosIdentity(invalid));
  }

  for (const id of [dev, rel]) {
    const parsed = parsePlistXml(appInfoPlist(id));
    assert.equal(parsed.CFBundleIdentifier, id.bundleId);
    assert.equal(parsed.CFBundleDisplayName, id.bundleName);
    assert.equal(parsed.CFBundleName, id.bundleName);
    assert.equal(parsed.CFBundleShortVersionString, id.version);
    assert.equal(parsed.CFBundleVersion, id.bundleVersion);
    assert.equal(parsed.CFBundleURLTypes, undefined);
    assert.deepEqual(parsed.CFBundleDocumentTypes, [
      {
        CFBundleTypeName: 'Files and Folders',
        CFBundleTypeRole: MACOS_DOCUMENT_TYPE_ROLE,
        LSHandlerRank: MACOS_DOCUMENT_HANDLER_RANK,
        LSItemContentTypes: [...MACOS_DOCUMENT_CONTENT_TYPES],
      },
    ]);
    assert.deepEqual(parsed.NSServices, [
      {
        NSMenuItem: { default: id.actionLabelEn },
        NSMessage: MACOS_SERVICE_SELECTOR,
        NSPortName: id.bundleName,
        NSRequiredContext: {},
        NSSendFileTypes: [...MACOS_SERVICE_SEND_FILE_TYPES],
        NSSendTypes: [...MACOS_SERVICE_SEND_TYPES],
      },
    ]);
  }

  assert.equal(
    servicesMenuStrings(rel, 'zh-Hans'),
    '"Share with WindShare" = "用 WindShare 分享";\n',
  );
  assert.equal(
    servicesMenuStrings(dev, 'zh-Hans'),
    '"Share with WindShare (Dev)" = "用 WindShare 分享 (Dev)";\n',
  );
  const appPlist = appInfoPlist(rel);
  const parsedRelPlist = parsePlistXml(appPlist);

  const root = await mkdtemp(join(tmpdir(), 'windshare-macos-meta-'));
  try {
    await writeMacosMeta(root, dev);
    const meta = await readFile(join(root, 'install-meta.sh'), 'utf8');
    assert.ok(meta.includes(`BUNDLE_ID='${dev.bundleId}'`));
    assert.ok(meta.includes(`APP_NAME='${dev.appName}'`));
    assert.ok(meta.includes(`BIN_NAME='${dev.binName}'`));
    if (process.platform === 'darwin') {
      const appPlistPath = join(root, 'App-Info.plist');
      const stringsPath = join(root, 'ServicesMenu.strings');
      await writeFile(appPlistPath, appPlist);
      await writeFile(stringsPath, servicesMenuStrings(rel, 'zh-Hans'));
      for (const file of [appPlistPath, stringsPath]) {
        const lint = spawnSync('plutil', ['-lint', '-s', file], { encoding: 'utf8' });
        assert.equal(lint.status, 0, lint.stderr || lint.stdout);
      }
      const converted = spawnSync('plutil', ['-convert', 'json', '-o', '-', appPlistPath], { encoding: 'utf8' });
      assert.equal(converted.status, 0, converted.stderr || converted.stdout);
      assert.deepEqual(JSON.parse(converted.stdout), parsedRelPlist);
    }
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

async function stageMacosInstall(staging, id, executableScript = '#!/bin/sh\nexit 0\n') {
  const appDir = join(staging, id.appName);
  await mkdir(join(appDir, 'Contents', 'MacOS'), { recursive: true });
  const execPath = join(appDir, 'Contents', 'MacOS', 'windshare');
  await writeFile(execPath, executableScript);
  await chmod(execPath, 0o755);
  await writeMacosMeta(staging, id);
  for (const script of ['install.sh', 'uninstall.sh']) {
    const dest = join(staging, script);
    await copyFile(join(desktopDir, 'install', 'macos', script), dest);
    await chmod(dest, 0o755);
  }
  return { appDir, execPath };
}

test('macOS install.sh persists uninstaller and uninstall.sh removes bundle, CLI wrapper, and support dir', {
  skip: process.platform === 'win32',
}, async () => {
  const root = await mkdtemp(join(tmpdir(), 'windshare-macos-install-'));
  try {
    const id = macosIdentity({ channel: 'development', version: '0.1.0', architecture: 'arm64' });
    const staging = join(root, 'staging');
    await stageMacosInstall(staging, id);

    const destdir = join(root, 'destdir');
    // Seed a pre-existing symlink to verify install.sh replaces it cleanly without writing through it.
    const preTarget = join(root, 'pre-existing-target');
    await writeFile(preTarget, 'keep-intact\n');
    const binLauncher = join(destdir, 'usr', 'local', 'bin', id.binName);
    await mkdir(join(destdir, 'usr', 'local', 'bin'), { recursive: true });
    await symlink(preTarget, binLauncher);

    const installRes = spawnSync('bash', [join(staging, 'install.sh'), '--system'], {
      env: { ...process.env, DESTDIR: destdir },
      encoding: 'utf8',
    });
    assert.equal(installRes.status, 0, installRes.stderr);
    assert.equal(await readFile(preTarget, 'utf8'), 'keep-intact\n');
    assert.ok(existsSync(join(destdir, 'Applications', id.appName, 'Contents', 'MacOS', 'windshare')));
    const launcherStat = await lstat(binLauncher);
    assert.equal(launcherStat.isFile(), true);
    assert.equal(launcherStat.isSymbolicLink(), false);
    assert.equal(launcherStat.mode & 0o111, 0o111);
    const launcherContent = await readFile(binLauncher, 'utf8');
    assert.ok(launcherContent.includes('# windshare-macos-cli-wrapper'));
    assert.ok(launcherContent.includes('export WINDSHARE_MACOS_CLI_LAUNCH=1'));
    assert.ok(launcherContent.includes(`exec '/Applications/${id.appName}/Contents/MacOS/windshare' "$@"`));
    const persistedSupportDir = join(destdir, 'Library', 'Application Support', 'windshare', id.channel);
    const persistedUninstall = join(persistedSupportDir, 'uninstall.sh');
    assert.ok(existsSync(persistedUninstall));
    const persistedMeta = await readFile(join(persistedSupportDir, 'install-meta.sh'), 'utf8');
    assert.ok(persistedMeta.includes("INSTALL_MODE='system'"));
    const stagingMeta = await readFile(join(staging, 'install-meta.sh'), 'utf8');
    assert.equal(stagingMeta.includes('INSTALL_MODE='), false);

    // Delete the staging archive directory before uninstalling to verify the persisted uninstaller works standalone.
    await rm(staging, { recursive: true, force: true });
    const uninstallRes = spawnSync('bash', [persistedUninstall, '--system'], {
      env: { ...process.env, DESTDIR: destdir },
      encoding: 'utf8',
    });
    assert.equal(uninstallRes.status, 0, uninstallRes.stderr);
    assert.equal(existsSync(join(destdir, 'Applications', id.appName)), false);
    assert.equal(existsSync(persistedSupportDir), false);
    await assert.rejects(() => lstat(binLauncher), { code: 'ENOENT' });

    // Verify --user install produces a runnable wrapper forwarding WINDSHARE_MACOS_CLI_LAUNCH and args,
    // and uninstall clears channel-scoped SuperShare state while leaving unrelated bin files untouched.
    const fakeHome = join(root, 'home');
    const userStaging = join(root, 'user-staging');
    const { execPath: userStagedExec } = await stageMacosInstall(
      userStaging,
      id,
      '#!/bin/sh\nprintf "%s|%s|%s\\n" "$WINDSHARE_MACOS_CLI_LAUNCH" "$1" "$2"\n',
    );
    const userDestdir = join(root, 'user-destdir');
    const userInstallRes = spawnSync('bash', [join(userStaging, 'install.sh'), '--user'], {
      env: { ...process.env, HOME: fakeHome, DESTDIR: userDestdir },
      encoding: 'utf8',
    });
    assert.equal(userInstallRes.status, 0, userInstallRes.stderr);
    const userBinLauncher = join(userDestdir, fakeHome, '.local', 'bin', id.binName);
    const userLauncherContent = await readFile(userBinLauncher, 'utf8');
    assert.ok(userLauncherContent.includes(`exec '${fakeHome}/Applications/${id.appName}/Contents/MacOS/windshare' "$@"`));

    // Place a stub executable at the un-prefixed HOME path so we can execute the generated
    // wrapper directly without invoking install.sh with an empty DESTDIR (which touches lsregister/pbs).
    const runnableExecDir = join(fakeHome, 'Applications', id.appName, 'Contents', 'MacOS');
    await mkdir(runnableExecDir, { recursive: true });
    const runnableExec = join(runnableExecDir, 'windshare');
    await copyFile(userStagedExec, runnableExec);
    await chmod(runnableExec, 0o755);
    const directRun = spawnSync(userBinLauncher, ['--live-share', 'a b.txt'], {
      encoding: 'utf8',
    });
    assert.equal(directRun.status, 0, directRun.stderr);
    assert.equal(directRun.stdout.trim(), '1|--live-share|a b.txt');

    // Replace the user launcher with an unrelated script and confirm uninstall preserves it.
    await writeFile(userBinLauncher, '#!/bin/sh\necho custom\n');
    const supershareDir = join(userDestdir, fakeHome, 'Library', 'Application Support', 'windshare', 'desktop', id.channel);
    const supershareFile = join(supershareDir, 'supershare');
    await mkdir(supershareDir, { recursive: true });
    await writeFile(supershareFile, 'state');
    const userUninstall = join(userDestdir, fakeHome, 'Library', 'Application Support', 'windshare', id.channel, 'uninstall.sh');
    const userUninstallRes = spawnSync('bash', [userUninstall, '--user'], {
      env: { ...process.env, HOME: fakeHome, DESTDIR: userDestdir },
      encoding: 'utf8',
    });
    assert.equal(userUninstallRes.status, 0, userUninstallRes.stderr);
    assert.equal(existsSync(supershareFile), false);
    assert.equal(existsSync(join(userDestdir, fakeHome, 'Applications', id.appName)), false);
    assert.equal(await readFile(userBinLauncher, 'utf8'), '#!/bin/sh\necho custom\n');
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test('macOS uninstall.sh enforces persisted INSTALL_MODE, privileges, leftover cleanup, and honest no-op output', {
  skip: process.platform === 'win32',
}, async () => {
  const root = await mkdtemp(join(tmpdir(), 'windshare-macos-uninstall-mode-'));
  try {
    const id = macosIdentity({ channel: 'development', version: '0.1.0', architecture: 'arm64' });
    const staging = join(root, 'staging');
    await stageMacosInstall(staging, id);
    const destdir = join(root, 'destdir');
    const fakeHome = join(root, 'home');
    const stagedEnv = { ...process.env, HOME: fakeHome, DESTDIR: destdir };
    delete stagedEnv.INSTALL_MODE;

    const sysInstall = spawnSync('bash', [join(staging, 'install.sh'), '--system'], {
      env: stagedEnv,
      encoding: 'utf8',
    });
    assert.equal(sysInstall.status, 0, sysInstall.stderr);
    const sysSupportDir = join(destdir, 'Library', 'Application Support', 'windshare', id.channel);
    const sysUninstall = join(sysSupportDir, 'uninstall.sh');
    const sysApp = join(destdir, 'Applications', id.appName);
    const sysBin = join(destdir, 'usr', 'local', 'bin', id.binName);

    // Seed per-user SuperShare state under destdir and under real fakeHome to verify
    // system uninstall failures never silently fall back to user mode and wipe user state.
    const stagedSupershare = join(destdir, fakeHome, 'Library', 'Application Support', 'windshare', 'desktop', id.channel, 'supershare');
    await mkdir(dirname(stagedSupershare), { recursive: true });
    await writeFile(stagedSupershare, 'keep');

    const conflictRes = spawnSync('bash', [sysUninstall, '--user'], { env: stagedEnv, encoding: 'utf8' });
    assert.notEqual(conflictRes.status, 0);
    assert.match(conflictRes.stderr, /Refusing --user.*system installation/);
    assert.ok(existsSync(sysApp));
    assert.ok(existsSync(stagedSupershare));

    // Real-host privilege guards (empty DESTDIR) must fail fast before touching host or user state.
    const hostEnv = { ...process.env, HOME: fakeHome };
    delete hostEnv.DESTDIR;
    delete hostEnv.INSTALL_MODE;
    if (typeof process.getuid === 'function' && process.getuid() !== 0) {
      const hostUserApp = join(fakeHome, 'Applications', id.appName);
      const hostSupershare = join(fakeHome, 'Library', 'Application Support', 'windshare', 'desktop', id.channel, 'supershare');
      await mkdir(hostUserApp, { recursive: true });
      await mkdir(dirname(hostSupershare), { recursive: true });
      await writeFile(hostSupershare, 'keep-host');

      const noSudoSys = spawnSync('bash', [sysUninstall], { env: hostEnv, encoding: 'utf8' });
      assert.notEqual(noSudoSys.status, 0);
      assert.match(noSudoSys.stderr, /System uninstall requires root privileges/);
      assert.ok(existsSync(hostUserApp));
      assert.ok(existsSync(hostSupershare));

      const noSudoInstall = spawnSync('bash', [join(staging, 'install.sh'), '--system'], { env: hostEnv, encoding: 'utf8' });
      assert.notEqual(noSudoInstall.status, 0);
      assert.match(noSudoInstall.stderr, /System install requires root privileges/);

      // Unbound archive uninstall.sh without flags must refuse to guess user mode and delete
      // SuperShare state when only a system install exists.
      const autoMismatch = spawnSync('bash', [join(staging, 'uninstall.sh')], { env: stagedEnv, encoding: 'utf8' });
      assert.notEqual(autoMismatch.status, 0);
      assert.match(autoMismatch.stderr, /No user installation.*system installation exists/);
      assert.ok(existsSync(stagedSupershare));
      assert.ok(existsSync(sysApp));
    }

    // Explicit --user on an empty user scope stays idempotent (exit 0) and reports nothing to remove,
    // while ignoring ambient INSTALL_MODE env vars.
    await rm(stagedSupershare, { force: true });
    const explicitEmpty = spawnSync('bash', [join(staging, 'uninstall.sh'), '--user'], {
      env: { ...stagedEnv, INSTALL_MODE: 'system' },
      encoding: 'utf8',
    });
    assert.equal(explicitEmpty.status, 0, explicitEmpty.stderr);
    assert.match(explicitEmpty.stdout, /not installed.*nothing to remove/);
    assert.match(explicitEmpty.stderr, /system installation exists/);

    // Simulate a user manually dragging WindShare.app to Trash, then running persisted uninstall.sh
    // without --system: leftover CLI wrapper and support dir must still be cleaned up.
    await rm(sysApp, { recursive: true, force: true });
    const leftoverCleanup = spawnSync('bash', [sysUninstall], { env: stagedEnv, encoding: 'utf8' });
    assert.equal(leftoverCleanup.status, 0, leftoverCleanup.stderr);
    assert.match(leftoverCleanup.stdout, /Removed WindShare/);
    assert.equal(existsSync(sysBin), false);
    assert.equal(existsSync(sysSupportDir), false);

    // Re-running uninstall once everything is gone stays idempotent and honest.
    const secondRun = spawnSync('bash', [join(staging, 'uninstall.sh'), '--system'], { env: stagedEnv, encoding: 'utf8' });
    assert.equal(secondRun.status, 0, secondRun.stderr);
    assert.match(secondRun.stdout, /not installed.*nothing to remove/);

    // Verify persisted user uninstaller works without --user and refuses --system.
    const userInstall = spawnSync('bash', [join(staging, 'install.sh'), '--user'], { env: stagedEnv, encoding: 'utf8' });
    assert.equal(userInstall.status, 0, userInstall.stderr);
    const userSupportDir = join(destdir, fakeHome, 'Library', 'Application Support', 'windshare', id.channel);
    const userUninstall = join(userSupportDir, 'uninstall.sh');
    const userMeta = await readFile(join(userSupportDir, 'install-meta.sh'), 'utf8');
    assert.ok(userMeta.includes("INSTALL_MODE='user'"));

    const userConflict = spawnSync('bash', [userUninstall, '--system'], { env: stagedEnv, encoding: 'utf8' });
    assert.notEqual(userConflict.status, 0);
    assert.match(userConflict.stderr, /Refusing --system.*user installation/);

    if (typeof process.getuid === 'function' && process.getuid() === 0) {
      const rootUserUninstall = spawnSync('bash', [userUninstall], { env: hostEnv, encoding: 'utf8' });
      assert.notEqual(rootUserUninstall.status, 0);
      assert.match(rootUserUninstall.stderr, /not with sudo/);
    }

    const userRemove = spawnSync('bash', [userUninstall], { env: stagedEnv, encoding: 'utf8' });
    assert.equal(userRemove.status, 0, userRemove.stderr);
    assert.equal(existsSync(join(destdir, fakeHome, 'Applications', id.appName)), false);
    assert.equal(existsSync(userSupportDir), false);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});
