import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { appendFile, chmod, mkdir, mkdtemp, readdir, readFile, readlink, rename, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { LICENSE_FILES, stageLicenses } from '../licenses.mjs';
import { FALLBACK_DEB_DEPENDS, buildDebPackage, debPostinstScript, hasDpkgDeb, parseShlibDeps } from './build-deb.mjs';
import { resolveLinuxPackagingPlan } from './plan.mjs';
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
  stageLinuxInstaller,
  systemInstallShadowPaths,
  userInstallShadowPaths,
  warnShadowingSystemInstallSh,
  warnShadowingUserInstallSh,
  writeDesktopIntegrationFiles,
  writeLinuxMeta,
  writeLinuxTemplates,
} from './entries.mjs';

const linuxInstallDir = dirname(fileURLToPath(import.meta.url));

const desktopEscapes = [
  ['\\', String.raw`\\\\`],
  ['$', String.raw`\\$`],
  ['"', String.raw`\\"`],
  ['`', '\\\\`'],
  ['\n', String.raw`\n`],
  ['\r', String.raw`\r`],
  ['\t', String.raw`\t`],
];

test('Desktop entries encode quoted Exec arguments as single-line strings', () => {
  for (const [literal, encoded] of desktopEscapes) {
    assert.equal(quoteDesktopArg(`/home/a${literal}b/app`), `"/home/a${encoded}b/app"`);
  }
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
  assert.ok(script.includes("exec '/opt/Wind Share/windshare' --nautilus-share"));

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
    assert.ok(scriptTemplate.includes(`exec ${EXEC_SHELL_PLACEHOLDER} --nautilus-share`));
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
  for (const pkg of ['libc6', 'libgcc-s1', 'libvulkan1',
    'libxkbcommon0', 'libxkbcommon-x11-0', 'libxcb1']) {
    assert.ok(FALLBACK_DEB_DEPENDS.includes(pkg), `missing fallback dependency ${pkg}`);
  }
  assert.doesNotMatch(FALLBACK_DEB_DEPENDS, /\b(libfontconfig1|libfreetype6)\b/u);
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

  const installSh = await readFile(join(linuxInstallDir, 'install.sh'), 'utf8');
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
  const script = join(linuxInstallDir, 'thunar-uca.py');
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
    await mkdir(dirname(userUca), { recursive: true });
    const unrelated = userUca + '.windshare.tmp';
    await writeFile(unrelated, 'personal');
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
    assert.equal(await readFile(unrelated, 'utf8'), 'personal');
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

async function stageFixture(root, id) {
  const staging = join(root, 'staging');
  await stageLinuxInstaller(staging, id);
  await stageLicenses(staging);
  for (const file of ['windshare', 'libwindshare_host.so', 'libwindshare_shell.so', 'README.txt']) {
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
  return staging;
}

async function assertInstalledLicenses(staging, app) {
  for (const name of LICENSE_FILES) {
    const installed = join(app, name);
    assert.deepEqual(await readFile(installed), await readFile(join(staging, name)), name);
    assert.equal((await stat(installed)).mode & 0o777, 0o644);
  }
}

const linuxOnly = { skip: process.platform !== 'linux' };

function bashWord(value) {
  return execFileSync('bash', ['-c', 'printf %q "$1"', 'test', value], { encoding: 'utf8' });
}

async function archiveFixture(t, homeName = 'home') {
  const root = await mkdtemp(join(tmpdir(), 'windshare-archive-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const id = linuxIdentity({ channel: 'release', version: '1.2.3' });
  const staging = await stageFixture(root, id);
  const home = join(root, homeName);
  const system = join(root, 'system');
  const share = join(home, '.local', 'share');
  const app = join(home, '.local', 'lib', 'windshare', id.channel);
  const sysApp = join(system, 'usr', 'lib', id.installSubdir);
  const extension = join(root, 'nautilus');
  const tools = join(root, 'tools');
  await mkdir(tools);
  await mkdir(extension);
  await writeFile(join(tools, 'pkg-config'), '#!/bin/sh\necho "$EXTENSION"\n', { mode: 0o755 });
  const env = {
    ...process.env, HOME: home, TMPDIR: root, XDG_DATA_HOME: share, XDG_CONFIG_HOME: join(home, '.config'),
    DESTDIR: system, DPKG_ROOT: system, EXTENSION: extension, PATH: tools + ':' + process.env.PATH,
  };
  function invoke(script, ...args) {
    return spawnSync('bash', [script, ...args], { env, encoding: 'utf8', timeout: 10_000 });
  }
  function run(script, ...args) {
    const result = invoke(script, ...args);
    assert.equal(result.status, 0, result.stderr);
  }
  function refuse(script, ...args) {
    const result = invoke(script, ...args);
    assert.equal(result.status, 1, result.stderr);
  }
  return {
    root, id, staging, home, app, system, sysApp, share, extension, tools, invoke, run, refuse,
    install: join(staging, 'install.sh'), uninstall: join(staging, 'uninstall.sh'),
    launcher: join(home, '.local', 'bin', id.binName),
    activation: join(share, 'windshare', 'desktop', id.channel, 'supershare'),
  };
}

test('User archive launchers match packaged entries for special executable paths', linuxOnly, async t => {
  const home = '100% & ' + desktopEscapes.map(([literal]) => literal).join('x');
  const { id, app, share, install, run } = await archiveFixture(t, home);
  run(install, '--user');
  const exe = join(app, 'windshare');
  const entries = [
    [join('applications', `${id.appId}.desktop`), desktopEntry(id, exe)],
    [join('kio', 'servicemenus', id.serviceMenuName), dolphinServiceMenu(id, exe)],
    [join('kservices5', 'ServiceMenus', id.serviceMenuName), dolphinServiceMenu(id, exe, { plasma5: true })],
    [join('nemo', 'actions', id.nemoActionName), nemoAction(id, exe)],
    [join('nautilus', 'scripts', id.scriptName), nautilusScript(id, exe)],
  ];
  for (const [path, expected] of entries) {
    assert.equal(await readFile(join(share, path), 'utf8'), expected, path);
  }
});

test('User archives reject a home made entirely of slashes', linuxOnly, async t => {
  const { staging, refuse } = await archiveFixture(t);
  // Exercise selection alone so a regression cannot write to the filesystem root.
  refuse('-c', 'SCRIPT_DIR="$0"; source "$SCRIPT_DIR/installation.sh"; HOME=/// select_installation install --user', staging);
});

test('Live system archives require root before locking or creating installation files', linuxOnly, async t => {
  if (process.geteuid() === 0) return t.skip('requires an unprivileged caller');
  const { staging, install, uninstall, invoke, tools } = await archiveFixture(t);
  // Ignore any local WindShare package and stop before host writes even if the check regresses.
  const query = join(tools, 'dpkg-query');
  await writeFile(query, '#!/bin/sh\nexit 1\n', { mode: 0o755 });
  await appendFile(join(staging, 'installation.sh'), '\nlock_archive() { exit 2; }\n');

  const live = (script, destdir = '') => invoke('-c', 'DESTDIR="$1" exec bash "$0" --system', script, destdir);
  for (const [script, destdir] of [[install, ''], [uninstall, '/'], [install, '/.']]) {
    const result = live(script, destdir);
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, /requires root/u);
    assert.ok(result.stderr.includes(`sudo ${bashWord(script)} --system`), result.stderr);
  }

  if (existsSync('/var/lib/dpkg')) {
    await writeFile(query, '#!/bin/sh\necho "windshare-desktop: /usr/bin/windshare"\n');
    const result = live(uninstall);
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, /package manager/u);
    assert.doesNotMatch(result.stderr, /sudo/u);
  }
});

async function interruptArchive(tools, command, script) {
  const hook = join(tools, command);
  await writeFile(hook, ['#!/bin/bash', 'set -eu', script, 'exec /usr/bin/' + command + ' "$@"', ''].join('\n'), { mode: 0o755 });
  return () => rm(hook);
}

test('An interrupted fresh archive can be retried or removed from the extracted package', linuxOnly, async t => {
  const { app, sysApp, tools, install, uninstall, run, refuse, launcher, invoke } = await archiveFixture(t);
  const resume = await interruptArchive(tools, 'ln', 'exit 1');
  for (const mode of ['--user', '--system']) refuse(install, mode);
  await resume();
  assert.ok(existsSync(join(app, 'windshare')));
  assert.ok(existsSync(join(sysApp, 'windshare')));
  // Recovery must not collect an active writer's partial copy.
  const busy = invoke('-c', 'flock "$DESTDIR/usr/lib/windshare" bash "$1" --system', 'test', uninstall);
  assert.equal(busy.status, 1, busy.stderr);
  assert.ok(existsSync(join(sysApp, 'windshare')));
  run(uninstall, '--system');
  assert.equal(existsSync(sysApp), false);
  run(install, '--user');
  assert.equal(await readlink(launcher), join(app, 'windshare'));
  run(join(app, 'uninstall.sh'));
  assert.equal(existsSync(app), false);
});

test('A killed copy leaves the old executable intact and no partial file after retry', linuxOnly, async t => {
  const { staging, sysApp, tools, install, uninstall, run, invoke } = await archiveFixture(t);
  run(install, '--system');
  const exe = join(sysApp, 'windshare');
  await writeFile(join(staging, 'windshare'), 'complete replacement');
  const resume = await interruptArchive(tools, 'install', [
    'if [[ "${@: -2:1}" == */windshare ]]; then',
    '  printf partial > "${!#}"',
    '  kill -KILL "$PPID"',
    '  exit 1',
    'fi',
  ].join('\n'));
  const result = invoke(install, '--system');
  assert.equal(result.signal, 'SIGKILL', result.stderr);
  assert.equal(await readFile(exe, 'utf8'), 'fixture:windshare\n');
  await resume();
  run(install, '--system');
  assert.equal(await readFile(exe, 'utf8'), 'complete replacement');
  run(uninstall, '--system');
  assert.equal(existsSync(sysApp), false);
});

test('Uninstall recovers a killed receipt commit without removing a customized file', linuxOnly, async t => {
  const { staging, sysApp, tools, install, uninstall, run, invoke } = await archiveFixture(t);
  run(install, '--system');
  await writeFile(join(staging, 'windshare'), 'v2');
  const resume = await interruptArchive(tools, 'mv', [
    'target="$DESTDIR/usr/lib/windshare"',
    'if [[ "${!#}" == "$target/.archive-receipt" && "$(<"$target/windshare")" == v2 ]]; then',
    '  kill -KILL "$PPID"',
    '  exit 1',
    'fi',
  ].join('\n'));
  const result = invoke(install, '--system');
  assert.equal(result.signal, 'SIGKILL', result.stderr);
  await resume();
  const notes = join(sysApp, 'README.txt');
  await writeFile(notes, 'personal');
  run(uninstall, '--system');
  assert.equal(await readFile(notes, 'utf8'), 'personal');
  assert.deepEqual(await readdir(sysApp), ['README.txt']);
});

test('Repeated upgrade interruptions preserve customized files and retire the fallback only after commit', linuxOnly, async t => {
  const { id, staging, app, share, tools, extension, install, run, refuse } = await archiveFixture(t);
  const script = join(share, 'nautilus', 'scripts', id.scriptName);
  const menu = join(share, 'kio', 'servicemenus', id.serviceMenuName);
  const exe = join(app, 'windshare');
  run(install, '--user');
  const originalMenu = await readFile(menu);
  const fallback = await readFile(script);
  await writeFile(join(extension, id.nautilusLibName), 'system extension');
  for (const version of ['v2', 'v3']) {
    await writeFile(join(staging, 'windshare'), version);
    const resume = await interruptArchive(tools, 'mv', [
      'app="$HOME/.local/lib/windshare/release"',
      'if [[ "${!#}" == "$app.receipt" && "$(<"$app/windshare")" == ' + version + ' ]]; then exit 1; fi',
    ].join('\n'));
    refuse(install, '--user');
    await resume();
    assert.equal(await readFile(exe, 'utf8'), version);
    assert.deepEqual(await readFile(script), fallback);
    await writeFile(menu, 'personal menu');
    refuse(install, '--user');
    assert.equal(await readFile(menu, 'utf8'), 'personal menu');
    await writeFile(menu, originalMenu);
  }
  run(install, '--user');
  assert.equal(existsSync(script), false);
  await writeFile(exe, 'v2');
  run(join(app, 'uninstall.sh'));
  assert.equal(await readFile(exe, 'utf8'), 'v2');
});

test('Archive upgrades use the previous receipt and uninstall preserves unknown and replaced files', linuxOnly, async t => {
  const { id, app, share, launcher, staging, install, run, refuse, activation } = await archiveFixture(t);
  const exe = join(app, 'windshare');
  const desktop = join(share, 'applications', id.appId + '.desktop');
  const menu = join(share, 'kio', 'servicemenus', id.serviceMenuName);
  const backup = join(app, 'notes', 'backup');
  await mkdir(dirname(backup), { recursive: true });
  await writeFile(backup, 'personal');
  await writeFile(exe, 'foreign');
  refuse(install, '--user');
  assert.equal(await readFile(exe, 'utf8'), 'foreign');
  assert.equal(existsSync(desktop), false);
  await rm(exe);

  // The default XDG roots must match their explicit equivalents on upgrade.
  run('-c', 'HOME="$HOME///" XDG_DATA_HOME= XDG_CONFIG_HOME= exec bash "$0" --user', install);
  assert.equal(await readlink(launcher), exe);
  await writeFile(join(staging, 'windshare'), 'v2');
  run(install, '--user');
  assert.equal(await readFile(exe, 'utf8'), 'v2');
  await mkdir(dirname(activation), { recursive: true });
  await writeFile(activation, 'active');
  await rm(launcher);
  await writeFile(launcher, 'local wrapper');
  await writeFile(menu, 'custom menu');
  await writeFile(join(app, 'README.txt'), 'local documentation');
  const modifiedLicense = join(app, 'THIRD_PARTY_LICENSES', 'manrope-OFL.txt');
  await appendFile(modifiedLicense, 'local note');
  await rm(desktop);
  await symlink(backup, desktop);
  await writeFile(join(staging, 'windshare'), 'v3');
  refuse(install, '--user');
  assert.equal(await readFile(exe, 'utf8'), 'v2');
  refuse(join(app, 'uninstall.sh'), '--system');
  run(join(app, 'uninstall.sh'));
  assert.equal(existsSync(exe), false);
  assert.equal(existsSync(join(app, 'libwindshare_host.so')), false);
  assert.equal(await readFile(backup, 'utf8'), 'personal');
  assert.equal(await readlink(desktop), backup);
  assert.equal(await readFile(menu, 'utf8'), 'custom menu');
  assert.equal(await readFile(join(app, 'README.txt'), 'utf8'), 'local documentation');
  assert.equal(await readFile(launcher, 'utf8'), 'local wrapper');
  assert.ok((await readFile(modifiedLicense, 'utf8')).endsWith('local note'));
  assert.equal(existsSync(join(app, 'THIRD_PARTY_LICENSES', 'pion-sctp-LICENSE')), false);
  if (!existsSync(join('/usr/lib', id.installSubdir, 'windshare'))) assert.equal(existsSync(activation), false);
});

test('Archive cleanup respects redirects, independent links and shared activation', linuxOnly, async t => {
  const { root, id, app, activation, launcher, extension, install, uninstall, run, refuse } = await archiveFixture(t);
  await mkdir(dirname(activation), { recursive: true });
  await writeFile(activation, 'active');
  await mkdir(dirname(launcher), { recursive: true });
  await symlink(join(app, 'windshare'), launcher);
  run(uninstall, '--user');
  await assert.rejects(readlink(launcher), { code: 'ENOENT' });
  assert.equal(await readFile(activation, 'utf8'), 'active');

  run(install, '--user');
  const moved = join(root, 'moved');
  await rename(app, moved);
  await symlink(moved, app);
  refuse(install, '--user');
  refuse(uninstall, '--user');
  assert.ok(existsSync(join(moved, 'windshare')));
  assert.equal(await readlink(launcher), join(app, 'windshare'));
  await rm(app);
  await rename(moved, app);
  const licenses = join(app, 'THIRD_PARTY_LICENSES');
  await rename(licenses, moved);
  await symlink(moved, licenses);
  refuse(install, '--user');
  refuse(uninstall, '--user');
  await rm(licenses);
  await rename(moved, licenses);
  const receipt = app + '.receipt';
  const proof = await readFile(receipt);
  await writeFile(receipt, 'unrelated');
  refuse(uninstall, '--user');
  assert.ok(existsSync(join(app, 'windshare')));
  assert.equal(await readFile(receipt, 'utf8'), 'unrelated');
  await writeFile(receipt, proof);
  await writeFile(join(extension, id.nautilusLibName), 'system extension');
  run(install, '--user');
  assert.equal(existsSync(join(root, 'home/.local/share/nautilus/scripts', id.scriptName)), false);
  run(uninstall, '--user');
  assert.equal(existsSync(app), false);
  assert.equal(await readFile(activation, 'utf8'), 'active');
});

test('Both system uninstallers follow the original Nautilus directory after relocation', linuxOnly, async t => {
  const { id, system, install, uninstall, run, extension } = await archiveFixture(t);
  const old = join(system, extension, id.nautilusLibName);
  const other = join(system, 'usr/lib', id.multiarch, 'nautilus/extensions-4', id.nautilusLibName);
  const target = '/usr/lib/' + id.installSubdir + '/libwindshare_shell.so';
  await mkdir(dirname(other), { recursive: true });
  await symlink(target, other);
  const moved = system + ' moved';
  for (const script of [join(moved, 'usr/lib', id.installSubdir, 'uninstall.sh'), uninstall]) {
    run(install, '--system');
    assert.equal(await readlink(old), target);
    await rename(system, moved);
    run('-c', 'DESTDIR="$1" EXTENSION="" exec bash "$0" --system', script, moved);
    await rename(moved, system);
    await assert.rejects(readlink(old), { code: 'ENOENT' });
    assert.equal(await readlink(other), target);
  }
});

test('Nautilus migrations survive interrupted retirement and forget retired destinations', linuxOnly, async t => {
  const { id, system, install, uninstall, run, tools, invoke, extension } = await archiveFixture(t);
  const old = join(system, extension, id.nautilusLibName);
  const next = join(system, 'opt/gnome apps/nautilus/extensions-4', id.nautilusLibName);
  const upgrade = 'EXTENSION="/opt/gnome apps/nautilus/extensions-4/" exec bash "$0" --system';
  run(install, '--system');
  const target = await readlink(old);
  const resume = await interruptArchive(tools, 'rm', 'if [[ "${!#}" == ' + bashWord(old) + ' ]]; then exit 1; fi');
  const interrupted = invoke('-c', upgrade, install);
  await resume();
  assert.equal(interrupted.status, 1, interrupted.stderr);
  assert.equal(await readlink(old), target);
  assert.equal(await readlink(next), target);
  run('-c', upgrade, install);
  await assert.rejects(readlink(old), { code: 'ENOENT' });
  await symlink(target, old);
  run(uninstall, '--system');
  assert.equal(await readlink(old), target);
  await assert.rejects(readlink(next), { code: 'ENOENT' });
});

test('Only verified Nautilus locations and unchanged archive links can be retired', linuxOnly, async t => {
  const { id, system, sysApp, install, uninstall, run, refuse, extension } = await archiveFixture(t);
  const old = join(system, extension, id.nautilusLibName);
  const record = join(sysApp, '.nautilus-dirs');
  const drift = 'EXTENSION="" exec bash "$0" --system';
  run(install, '--system');
  const target = await readlink(old);
  const elsewhere = join(system, 'elsewhere');
  await rename(dirname(old), elsewhere);
  await symlink(elsewhere, dirname(old));
  refuse('-c', drift, uninstall);
  assert.equal(await readlink(old), target);
  await rm(dirname(old));
  await rename(elsewhere, dirname(old));

  // A changed target must survive even when command substitution would strip its suffix.
  await rm(old);
  await symlink(target + '\n', old);
  run('-c', drift, install);
  assert.equal(await readlink(old), target + '\n');
  await rm(old);
  await symlink(target, old);
  await writeFile(record, extension + '\n');
  run(uninstall, '--system');
  assert.equal(await readlink(old), target);
  assert.equal(await readFile(record, 'utf8'), extension + '\n');
});

test('Debian control and Nautilus extension use the same package architecture', linuxOnly, async t => {
  if (!hasDpkgDeb()) return t.skip('requires dpkg-deb');
  const root = await mkdtemp(join(tmpdir(), 'windshare-deb-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const architecture = process.arch === 'arm64' ? 'x64' : 'arm64';
  const plan = resolveLinuxPackagingPlan({ architecture });
  const { identity: id } = plan;
  const staging = await stageFixture(root, id);
  const debug = resolveLinuxPackagingPlan({ architecture, profile: 'debug', packageVersion: id.version });
  for (const variant of [plan, debug]) {
    const deb = await buildDebPackage({ staging, outputDir: root, plan: variant.deb });
    const unpacked = join(root, variant.profile);
    assert.equal(execFileSync('dpkg-deb', ['-f', deb, 'Architecture'], { encoding: 'utf8' }).trim(), id.debArchitecture);
    execFileSync('dpkg-deb', ['-x', deb, unpacked]);
    const extension = join(unpacked, 'usr/lib', id.multiarch, 'nautilus/extensions-4', id.nautilusLibName);
    assert.equal(await readlink(extension), `../../../${id.installSubdir}/libwindshare_shell.so`);
    assert.equal(await readFile(extension, 'utf8'), 'fixture:libwindshare_shell.so\n');
  }
});

test('Debian packages carry all notices and retain ownership over an archive overlay', linuxOnly, async t => {
  if (!hasDpkgDeb() || spawnSync('dpkg-query', ['--version']).status !== 0) return t.skip('requires dpkg');
  const { root, id, staging, install, uninstall, system, sysApp, extension, run, refuse, invoke } = await archiveFixture(t);
  const plan = resolveLinuxPackagingPlan({
    channel: id.channel,
    packageVersion: id.version,
    architecture: id.architecture,
  });
  const deb = await buildDebPackage({ staging, outputDir: root, plan: plan.deb });
  const control = join(root, 'control');
  const preinst = join(control, 'preinst');
  const executable = join(sysApp, 'windshare');
  const launcher = join(system, 'usr/bin', id.binName);
  const unpack = (...args) => {
    const result = spawnSync('dpkg-deb', args, { encoding: 'utf8' });
    assert.equal(result.status, 0, result.stderr);
  };
  unpack('-e', deb, control);
  run(preinst, 'install');
  run(install, '--system');
  refuse(preinst, 'install');
  unpack('-x', deb, system);
  const copyright = await readFile(join(system, 'usr/share/doc', id.packageName, 'copyright'));
  for (const name of LICENSE_FILES) {
    assert.ok(copyright.includes(await readFile(join(staging, name))), name);
  }
  run(preinst, 'upgrade');
  // Only one path is registered, so dpkg-query prints a match but exits 1.
  const db = join(system, 'var/lib/dpkg');
  await mkdir(join(db, 'info'), { recursive: true });
  await writeFile(join(db, 'status'), [
    'Package: ' + id.packageName, 'Status: install ok installed', 'Architecture: all',
    'Version: 1.2.3', 'Maintainer: Fixture <test@example.invalid>', 'Description: Fixture', '',
  ].join('\n'));
  const list = join(db, 'info', id.packageName + '.list');
  // Even an extension outside the new plan remains subject to package ownership.
  await writeFile(list, join(extension, id.nautilusLibName) + '\n');
  for (const script of [install, uninstall]) {
    const result = invoke('-c', 'EXTENSION="" exec bash "$0" --system', script);
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, /package manager/u);
  }
  await writeFile(list, '/usr/lib/' + id.installSubdir + '/windshare\n');
  const packageLink = await readlink(launcher);
  refuse(join(sysApp, 'uninstall.sh'), '--system');
  refuse(uninstall, '--system');
  assert.equal(await readlink(launcher), packageLink);
  assert.equal(await readFile(executable, 'utf8'), 'fixture:windshare\n');
  // No conflicting symlink or differing bytes can mask a missing dpkg guard.
  await rm(launcher);
  await writeFile(join(staging, 'windshare'), 'new version');
  refuse(install, '--system');
  assert.equal(await readFile(executable, 'utf8'), 'fixture:windshare\n');
  assert.ok(existsSync(join(sysApp, 'uninstall.sh')));
});

test('Linux install.sh and uninstall.sh preserve unrelated hicolor modes and install KDE Plasma 5 & 6 menus', async t => {
  if (process.platform !== 'linux') {
    t.skip('Linux installer execution requires Linux POSIX permissions');
    return;
  }
  const id = linuxIdentity({ channel: 'release', version: '1.2.3' });
  const root = await mkdtemp(join(tmpdir(), 'windshare-linux-install-'));
  try {
    const staging = await stageFixture(root, id);

    // System mode: install only WindShare's 7 icons with 0644 and leave unrelated hicolor directories untouched.
    const destdir = join(root, 'staging root');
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
    const systemApp = join(destdir, 'usr', 'lib', id.installSubdir);
    await assertInstalledLicenses(staging, systemApp);
    assert.equal((await stat(join(systemApp, '.archive-receipt'))).mode & 0o777, 0o600);
    const remove = `DESTDIR=${bashWord(destdir)} ${bashWord(join(systemApp, 'uninstall.sh'))} --system`;
    assert.ok(run.stdout.includes(remove), run.stdout);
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
    assert.equal(existsSync(join(destdir, 'usr', 'lib', id.installSubdir)), false);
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

    // Reinstall and remove with different spellings of the same XDG directories.
    run = spawnSync('bash', [join(staging, 'install.sh'), '--user'], {
      env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData + '///', XDG_CONFIG_HOME: xdgConfig + '/' },
      encoding: 'utf8',
    });
    assert.equal(run.status, 0, run.stderr);
    assert.match(run.stdout, /WindShare \(release\) installed to/u);
    await assertInstalledLicenses(staging, join(home, '.local', 'lib', 'windshare', id.channel));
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
      env: { ...process.env, HOME: home + '/', XDG_DATA_HOME: xdgData + '//', XDG_CONFIG_HOME: xdgConfig },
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
      const activation = join(xdgData, 'windshare', 'desktop', id.channel, 'supershare');
      await mkdir(dirname(activation), { recursive: true });
      await writeFile(activation, 'active');
      await rm(join(home, '.local', 'lib', 'windshare', id.channel), { recursive: true, force: true });
      run = spawnSync('bash', [join(staging, 'uninstall.sh'), '--user'], {
        env: { ...process.env, HOME: home, XDG_DATA_HOME: xdgData, XDG_CONFIG_HOME: xdgConfig },
        encoding: 'utf8',
      });
      assert.equal(run.status, 0, run.stderr);
      assert.equal(existsSync(thunarUca), false);
      assert.equal(existsSync(userDesktop), false);
      assert.equal(await readFile(activation, 'utf8'), 'active');
    }
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test('Nautilus forwards the intact URI list and reserves positional paths for manual use', async t => {
  if (process.platform !== 'linux') {
    t.skip('Nautilus script execution requires Linux bash');
    return;
  }
  const root = await mkdtemp(join(tmpdir(), 'windshare-nautilus-script-'));
  try {
    const fakeWindshare = join(root, 'Wind Share');
    // A line-based recorder would erase the same boundaries as the original bug.
    await writeFile(fakeWindshare, "#!/bin/sh\nprintf '%s\\0' \"$@\"\n", { mode: 0o755 });
    const script = nautilusScript(linuxIdentity(), fakeWindshare);
    function invoke(env, ...args) {
      const res = spawnSync('bash', ['-s', '--', ...args], {
        env: { PATH: process.env.PATH, HOME: root, ...env },
        input: script,
        encoding: 'utf8',
      });
      assert.equal(res.status, 0, res.stderr);
      assert.ok(res.stdout.endsWith('\0'));
      return res.stdout.slice(0, -1).split('\0');
    }

    const paths = '/tmp/report.txt\n/tmp/report.txt\n\n/tmp/a file.txt\n/tmp/b%0A\n';
    const uris = 'file:///tmp/report.txt\nfile:///tmp/report.txt%0A\nfile:///tmp/a%20file.txt\nfile:///tmp/b%250A\n';
    assert.deepEqual(
      invoke({ NAUTILUS_SCRIPT_SELECTED_FILE_PATHS: paths, NAUTILUS_SCRIPT_SELECTED_URIS: uris }, 'ignored'),
      ['--nautilus-share', uris],
    );

    // The native parser must see invalid selections too, never a guessed basename.
    for (const selection of ['', 'recent:///synthetic-recent-id\n', 'file:///tmp/a\nsftp://host/b\n']) {
      assert.deepEqual(
        invoke({ NAUTILUS_SCRIPT_SELECTED_URIS: selection }, 'ignored'),
        ['--nautilus-share', selection],
      );
    }
    assert.deepEqual(invoke({ NAUTILUS_SCRIPT_SELECTED_FILE_PATHS: paths }, 'ignored'), ['--nautilus-share', '']);
    assert.deepEqual(invoke({ NAUTILUS_SCRIPT_CURRENT_URI: 'file:///tmp' }, 'ignored'), ['--nautilus-share', '']);
    assert.deepEqual(invoke({}, '/tmp/a\nb', '/tmp/c'), ['--file-manager-share', '/tmp/a\nb', '/tmp/c']);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});
