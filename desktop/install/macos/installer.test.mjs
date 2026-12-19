import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { copyFile, cp, lstat, mkdir, mkdtemp, readdir, readFile, readlink, rename, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { stageMacosInstaller } from './entries.mjs';
import { resolveMacosPackagingPlan } from './plan.mjs';

const posix = { skip: process.platform === 'win32' };
const installation = (channel, version) => resolveMacosPackagingPlan({
  channel, env: { WINDSHARE_PACKAGE_VERSION: version },
}).appIdentity;
const development = installation('development', '0.1.0');
const developmentUpgrade = installation('development', '0.2.0');
const release = installation('release', '1.2.3');
const read = file => readFile(file, 'utf8');
const remove = path => rm(path, { recursive: true, force: true });

async function put(path, body, mode = 0o644) {
  await mkdir(dirname(path), { recursive: true });
  await writeFile(path, body, { mode });
}

function bundleFiles(app) {
  const contents = join(app, 'Contents');
  return {
    exe: join(contents, 'MacOS', 'windshare'),
    host: join(contents, 'Frameworks/libwindshare_host.dylib'),
    plist: join(contents, 'Info.plist'),
  };
}

async function snapshotUserInstallation(user) {
  const files = [
    user.exe, user.host, user.plist, user.cli, user.activation, user.receipt, user.uninstall,
    join(user.support, 'installation.sh'), join(user.support, 'install.meta'),
  ];
  return Object.fromEntries(await Promise.all(files.map(async path => [path, await read(path)])));
}

async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'windshare-macos-'));
  t.after(() => remove(root));
  const home = join(root, "user's home");
  const dest = join(root, "packager's stage");
  const tools = join(root, 'tools');
  // CI separately runs the signed package through the real macOS tools.
  const stub = (name, body) => put(join(tools, name), '#!/bin/sh\nset -eu\n' + body + '\n', 0o755);
  await stub('ditto', `if [ -n "\${CONTENDER:-}" ]; then
    installer="$CONTENDER"
    unset CONTENDER
    if bash "$installer" --user; then exit 1; fi
  fi
  [ "\${FAIL_AT:-}" != copy ] && cp -R "$1" "$2"`);
  await stub('codesign', '[ "${FAIL_AT:-}" != signature ]');
  await stub('plutil', 'cat "$6"');
  await stub('mv', `if [ "$1" = "\${KILL_FROM:-}" ] || [ "$2" = "\${KILL_TO:-}" ]; then
    /bin/mv "$@"
    kill -KILL "$PPID"
    exit 0
  fi
  case "$1" in
    */new/*)
      if [ "$2" = "\${FAIL_AT:-}" ]; then exit 1; fi
      if [ "$2" = "\${INTERRUPT_AFTER:-}" ]; then
        /bin/mv "$@"
        kill -TERM "$PPID"
        exit 0
      fi ;;
  esac
  exec /bin/mv "$@"`);

  await stub('rm', `if [ "\${KILL_CLEANUP:-}" = 1 ] && [ "$1" = -rf ]; then
    /bin/rm "$@"
    kill -KILL "$PPID"
    exit 0
  fi
  exec /bin/rm "$@"`);

  function run(script, args = [], overrides = {}, succeeds = true) {
    const env = {
      ...process.env, HOME: home, DESTDIR: dest, SUDO_USER: '', INSTALL_MODE: 'system',
      FAIL_AT: '', INTERRUPT_AFTER: '', KILL_FROM: '', KILL_TO: '', KILL_CLEANUP: '', CONTENDER: '',
      PATH: tools + ':' + process.env.PATH, ...overrides,
    };
    const result = spawnSync('bash', [script, ...args], { cwd: root, env, encoding: 'utf8', timeout: 10_000 });
    assert.ifError(result.error);
    if (env.KILL_FROM || env.KILL_TO || env.KILL_CLEANUP) assert.equal(result.signal, 'SIGKILL', result.stderr);
    assert.equal(result.status === 0, succeeds, [script, result.stdout, result.stderr].join('\n'));
    return result.stdout + result.stderr;
  }

  async function archive(id = development) {
    const dir = join(root, id.channel, id.version);
    await stageMacosInstaller(dir, id);
    const bundle = bundleFiles(join(dir, id.appName));
    await put(bundle.exe, `#!/bin/sh
# ${id.version}
printf '%s|%s|%s\\n' "$WINDSHARE_MACOS_CLI_LAUNCH" "$1" "$2"
`, 0o755);
    await put(bundle.host, id.version);
    await put(bundle.plist, id.bundleId);
    return { dir, ...bundle, install: join(dir, 'install.sh'), uninstall: join(dir, 'uninstall.sh') };
  }

  function paths(scope, id = development) {
    const base = scope === 'user' ? join(dest, home) : dest;
    const app = join(base, 'Applications', id.appName);
    const cli = join(base, scope === 'user' ? '.local/bin' : 'usr/local/bin', id.binName);
    const data = join(base, 'Library/Application Support/windshare');
    const support = join(data, id.channel);
    return {
      app, ...bundleFiles(app), cli, support, journal: join(support, '.upgrade'),
      uninstall: join(support, 'uninstall.sh'), receipt: join(support, 'receipt'),
      activation: join(data, 'desktop', id.channel, 'supershare'),
    };
  }
  return { root, home, dest, run, archive, user: paths('user'), system: paths('system'), paths };
}

test('macOS installs a standalone, scope-bound uninstaller and a runnable launcher', posix, async t => {
  const { home, run, archive, user, system } = await fixture(t);
  const pkg = await archive();
  const systemInstall = run(pkg.install, ['--system']);
  const userInstall = run(pkg.install, ['--user']);
  assert.match(run(system.uninstall, ['--user'], {}, false), /Refusing --user.*system installation/);
  assert.match(run(user.uninstall, ['--system'], {}, false), /Refusing --system.*user installation/);
  for (const scope of [system, user]) {
    const message = run(scope.uninstall, [], { DESTDIR: '' }, false);
    assert.match(message, /DESTDIR/);
    assert.doesNotMatch(message, /Run: sudo/);
  }
  // The generated launcher must use the real home, without the staging prefix.
  const runnable = bundleFiles(join(home, 'Applications', development.appName)).exe;
  await mkdir(dirname(runnable), { recursive: true });
  await copyFile(pkg.exe, runnable);
  const command = spawnSync(user.cli, ['--live-share', 'a b.txt'], { encoding: 'utf8' });
  assert.equal(command.status, 0, command.stderr);
  assert.equal(command.stdout.trim(), '1|--live-share|a b.txt');
  assert.ok((await lstat(system.cli)).isFile());
  assert.match(await read(system.cli), /exec '\/Applications\/WindShare Dev\.app\/Contents\/MacOS\/windshare'/);
  await remove(pkg.dir);
  await remove(system.app);
  // A copied command must work in a fresh terminal, even when the staging root needs quoting.
  for (const output of [systemInstall, userInstall]) {
    const command = output.match(/^Remove with: (.+)$/m)?.[1];
    assert.match(command, /^DESTDIR=/);
    run('-c', [command], { DESTDIR: '' });
  }
  for (const scope of [user, system]) {
    for (const path of [scope.cli, scope.app, scope.support]) assert.equal(existsSync(path), false, path);
  }
});

test('macOS refuses a backup uninstaller but accepts aliases of the installed directory', posix, async t => {
  const { root, dest, run, archive, user } = await fixture(t);
  const pkg = await archive();
  run(pkg.install, ['--user']);
  await put(user.activation, 'active');
  const original = await snapshotUserInstallation(user);
  const backup = join(root, 'backup');
  await cp(user.support, backup, { recursive: true });
  // The kernel follows a symlink before resolving .., even if Bash's logical
  // working directory would place the script back in the live installation.
  await mkdir(join(backup, 'child'));
  const link = join(user.support, 'linked-child');
  await symlink(join(backup, 'child'), link);
  for (const script of [join(backup, 'uninstall.sh'), `${link}/../uninstall.sh`]) {
    const message = run(script, [], {}, false);
    assert.ok(message.includes(backup) && message.includes(user.support), message);
    assert.deepEqual(await snapshotUserInstallation(user), original);
  }
  await rm(link);

  const alias = join(root, 'stage-alias');
  await symlink(dest, alias);
  run(user.uninstall, [], { DESTDIR: `${alias}///` });
  assert.equal(existsSync(user.app), false);
  assert.equal(existsSync(user.receipt), false);
});

test('macOS requires absolute staging paths and applies live privileges to root aliases', posix, async t => {
  const { root, run, archive } = await fixture(t);
  const pkg = await archive();
  // Stop before any writes to the live system even if a privilege check regresses.
  await remove(join(pkg.dir, development.appName));
  for (const DESTDIR of ['relative', '-option']) {
    assert.match(run(pkg.install, ['--user'], { DESTDIR }, false), /absolute DESTDIR/);
    assert.match(run(pkg.uninstall, ['--system'], { DESTDIR }, false), /absolute DESTDIR/);
  }
  const unresolved = `${root}/missing/../stage`;
  assert.match(run(pkg.install, ['--user'], { DESTDIR: unresolved }, false), /Cannot resolve.*DESTDIR/);
  const alias = join(root, 'root-alias');
  await symlink('/', alias);
  const isRoot = process.getuid() === 0;
  for (const DESTDIR of ['', '/', '///', '/.', '/..', alias]) {
    for (const [script, operation] of [[pkg.install, 'install'], [pkg.uninstall, 'uninstall']]) {
      const message = run(script, [isRoot ? '--user' : '--system'], { DESTDIR }, false);
      assert.match(message, isRoot ? /not with sudo/ : new RegExp(`System ${operation} requires root`));
    }
  }
});

test('macOS requires a usable home only for a user installation target', posix, async t => {
  const { run, archive, system } = await fixture(t);
  const pkg = await archive();
  run(pkg.install, ['--system']);
  // A staged system installation must work without a GUI user's home.
  for (const HOME of ['/', '///', 'relative', '']) {
    assert.match(run(pkg.install, ['--user'], { HOME }, false), /absolute user home/);
    run(pkg.uninstall, ['--system'], { HOME });
  }
  assert.equal(existsSync(system.app), false);
});

test('macOS keeps foreign applications, dangling links and custom commands', posix, async t => {
  const { root, run, archive, user } = await fixture(t);
  const pkg = await archive();
  const custom = join(user.app, 'my-file');
  await put(custom, 'keep');
  await put(user.cli, 'custom');
  assert.match(run(pkg.install, ['--user'], {}, false), /ownership/);
  run(pkg.uninstall, ['--user'], {}, false);
  assert.equal(await read(custom), 'keep');
  assert.equal(await read(user.cli), 'custom');
  await remove(user.app);
  const target = join(root, 'elsewhere');
  await symlink(target, user.app);
  run(pkg.install, ['--user'], {}, false);
  assert.equal(await readlink(user.app), target);
  await remove(user.app);

  assert.match(run(pkg.install, ['--user']), /Kept existing command/);
  assert.equal(await read(user.cli), 'custom');
  await remove(user.cli);
  await symlink(target, user.cli);
  assert.match(run(pkg.install, ['--user']), /Kept existing command/);
  assert.ok(existsSync(user.exe));
  await put(target, 'untouched');
  run(user.uninstall);
  assert.equal(await readlink(user.cli), target);
  assert.equal(await read(target), 'untouched');
  assert.equal(existsSync(user.app), false);
});

test('macOS uninstall preserves a command that replaced the installed launcher', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const pkg = await archive();
  run(pkg.install, ['--user']);
  await rm(user.cli);
  const replacement = '#!/bin/sh\necho custom\n';
  await put(user.cli, replacement, 0o755);

  run(user.uninstall);
  assert.equal(await read(user.cli), replacement);
  assert.equal(existsSync(user.app), false);
  assert.equal(existsSync(user.receipt), false);
});

test('macOS does not reclaim an edited wrapper, a modified bundle or a malformed receipt', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const pkg = await archive();
  run(pkg.install, ['--user']);
  const original = await read(user.cli);
  const edited = '# custom\n' + original;
  await put(user.cli, edited);
  assert.match(run(pkg.install, ['--user']), /Kept existing command/);
  assert.equal(await read(user.cli), edited);
  const added = join(user.app, 'Contents/Resources/extra');
  await put(added, 'keep');
  run(pkg.install, ['--user'], {}, false);
  const previous = await read(user.receipt);
  await put(user.receipt, 'unexpected\n');
  run(pkg.uninstall, ['--user'], {}, false);
  assert.equal(await read(added), 'keep');
  await put(user.receipt, previous);
  // Even a byte-for-byte copy of an old wrapper is not ours after a skipped install.
  await put(user.cli, original);
  run(user.uninstall);
  assert.equal(await read(added), 'keep');
  assert.equal(await read(user.cli), original);
  assert.equal(existsSync(user.receipt), false);
});

test('macOS preserves user settings and activation even after the last managed copy is removed', posix, async t => {
  const { run, archive, user, system, paths } = await fixture(t);
  const pkg = await archive();
  const rel = await archive(release);
  const other = paths('user', release);
  const settings = join(dirname(user.support), 'config.json');
  await put(user.activation, 'active');
  await put(other.activation, 'release');
  await put(settings, 'config');
  assert.match(run(pkg.uninstall, ['--user']), /nothing to remove/);
  run(pkg.install, ['--system']);
  if (process.getuid() !== 0) {
    assert.match(run(pkg.uninstall, [], {}, false), /No user installation.*system installation exists/);
  }
  assert.match(run(pkg.uninstall, ['--user']), /nothing to remove[\s\S]*system installation exists.*Run: DESTDIR=/);
  assert.equal(await read(user.activation), 'active');
  run(pkg.install, ['--user']);
  run(rel.install, ['--user']);
  run(pkg.uninstall, ['--user']);
  assert.equal(existsSync(user.app), false);
  assert.equal(await read(user.activation), 'active');
  assert.ok(existsSync(system.app));
  run(system.uninstall);
  assert.equal(await read(user.activation), 'active');
  run(pkg.install, ['--user']);
  run(user.uninstall);
  assert.equal(existsSync(user.app), false);
  assert.equal(existsSync(user.cli), false);
  assert.equal(existsSync(user.receipt), false);
  assert.equal(await read(user.activation), 'active');
  assert.equal(await read(other.activation), 'release');
  assert.ok(existsSync(other.exe));
  assert.equal(await read(settings), 'config');
  assert.match(run(pkg.uninstall, ['--user']), /not installed.*nothing to remove/);
});

test('macOS system upgrades and repeated removal preserve the user installation and activation', posix, async t => {
  const { run, archive, user, system } = await fixture(t);
  const old = await archive();
  const next = await archive(developmentUpgrade);
  run(old.install, ['--system']);
  run(old.install, ['--user']);
  await put(user.activation, 'active');
  const original = await snapshotUserInstallation(user);

  run(next.install, ['--system']);
  assert.equal(await read(system.exe), await read(next.exe));
  assert.deepEqual(await snapshotUserInstallation(user), original);

  const assertOnlyUserRemains = async () => {
    for (const path of [system.app, system.cli, system.support]) assert.equal(existsSync(path), false, path);
    assert.deepEqual(await snapshotUserInstallation(user), original);
  };
  run(system.uninstall);
  await assertOnlyUserRemains();
  // Only the archive uninstaller survives removal of the system installation.
  assert.match(run(next.uninstall, ['--system']), /nothing to remove[\s\S]*user installation exists/);
  await assertOnlyUserRemains();
});

test('macOS rejects an incomplete or misidentified upgrade without changing the installed version', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const old = await archive();
  const next = await archive(developmentUpgrade);
  run(old.install, ['--user']);
  await put(user.activation, 'active');
  const original = await snapshotUserInstallation(user);

  const assertRejected = async () => {
    run(next.install, ['--user'], {}, false);
    assert.deepEqual(await snapshotUserInstallation(user), original);
    await assertClean(user);
  };
  await put(next.plist, release.bundleId);
  await assertRejected();

  await put(next.plist, development.bundleId);
  await remove(next.host);
  await assertRejected();
});

test('macOS prepares upgrades before replacement and restores all components on failure', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const old = await archive();
  const next = await archive(developmentUpgrade);
  run(next.install, ['--user'], { FAIL_AT: user.receipt }, false);
  for (const path of [user.app, user.cli, user.receipt]) assert.equal(existsSync(path), false, path);
  run(old.install, ['--user']);
  await put(user.activation, 'active');
  const original = await snapshotUserInstallation(user);
  for (const failure of ['copy', 'signature', user.app, user.cli, user.receipt]) {
    run(next.install, ['--user'], { FAIL_AT: failure }, false);
    assert.deepEqual(await snapshotUserInstallation(user), original, failure);
  }
  run(next.install, ['--user'], { INTERRUPT_AFTER: user.cli }, false);
  assert.deepEqual(await snapshotUserInstallation(user), original);
  run(next.install, ['--user']);
  run(next.install, ['--user']);
  assert.equal(await read(user.exe), await read(next.exe));
  assert.equal(await read(user.activation), 'active');
  await remove(user.app);
  run(next.install, ['--user']);
  assert.ok(existsSync(user.exe));
  run(user.uninstall);
  assert.equal(existsSync(user.app), false);
});

async function assertClean(scope) {
  for (const path of [scope.support, dirname(scope.cli), dirname(scope.app)]) {
    const leftovers = (await readdir(path)).filter(name => /^\.(windshare\.|upgrade\b|lock$)/u.test(name));
    assert.deepEqual(leftovers, [], path);
  }
}

test('macOS excludes a concurrent install and resumes an interrupted rollback before staging', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const old = await archive();
  const next = await archive(developmentUpgrade);
  const install = (overrides) => run(next.install, ['--user'], overrides, false);
  assert.match(run(old.install, ['--user'], { CONTENDER: next.install }), /Cannot lock/);
  await put(user.activation, 'active');
  const original = await snapshotUserInstallation(user);

  install({ KILL_FROM: user.app });
  assert.equal(existsSync(user.app), false);
  assert.match(run(user.uninstall, [], {}, false), /Interrupted upgrade/);
  // Fail the new attempt independently so a successful reinstall cannot mask a failed restore.
  install({ FAIL_AT: 'copy' });
  assert.deepEqual(await snapshotUserInstallation(user), original);
  await assertClean(user);

  install({ KILL_FROM: user.receipt });
  install({ KILL_TO: user.app });
  install({ FAIL_AT: 'signature' });
  assert.deepEqual(await snapshotUserInstallation(user), original);
  await assertClean(user);

  install({ KILL_CLEANUP: '1' });
  install({ FAIL_AT: 'copy' });
  assert.equal(await read(user.exe), await read(next.exe));
  assert.equal(await read(user.activation), 'active');
  await assertClean(user);
});

test('macOS preserves user changes and backups until interrupted files can be identified', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const old = await archive();
  const next = await archive(developmentUpgrade);
  run(old.install, ['--user']);
  run(next.install, ['--user'], { KILL_TO: user.cli }, false);
  const wrapper = await read(user.cli);
  const journal = await read(user.journal);
  await put(user.journal, 'unrecognized\n');
  assert.match(run(next.install, ['--user'], {}, false), /Invalid upgrade record/);
  assert.equal(await read(user.journal), 'unrecognized\n');
  await put(user.journal, journal);

  const parent = dirname(user.app);
  const stage = join(parent, (await readdir(parent)).find(name => name.startsWith('.windshare.')));
  const moved = join(parent, 'moved');
  await rename(stage, moved);
  await symlink(moved, stage);
  assert.match(run(next.install, ['--user'], {}, false), /retained backups/);
  assert.equal(await readlink(stage), moved);
  await remove(stage);
  await rename(moved, stage);

  await put(user.cli, 'custom');
  assert.match(run(next.install, ['--user'], {}, false), /retained backups/);
  assert.equal(await read(user.cli), 'custom');
  assert.equal(await read(user.journal), journal);
  await put(user.cli, wrapper);
  run(next.install, ['--user'], { FAIL_AT: 'copy' }, false);
  assert.equal(await read(user.exe), await read(old.exe));
  await assertClean(user);
});

test('macOS retries an interrupted first install without claiming a skipped command', posix, async t => {
  const { run, archive, system } = await fixture(t);
  const pkg = await archive();
  await put(system.cli, 'mine');
  run(pkg.install, ['--system'], { KILL_TO: system.app }, false);
  run(pkg.install, ['--system']);
  assert.equal(await read(system.exe), await read(pkg.exe));
  assert.equal(await read(system.cli), 'mine');
  await assertClean(system);
  run(system.uninstall);
  assert.equal(await read(system.cli), 'mine');
});

test('macOS identifies pre-receipt development installs before changing any component', posix, async t => {
  const { run, archive, user } = await fixture(t);
  const pkg = await archive();
  const meta = join(user.support, 'install-meta.sh');
  await put(meta, 'previous install');
  await put(user.exe, 'old app');
  await put(user.cli, 'custom command');
  await put(user.activation, 'active');
  const message = run(pkg.install, ['--user'], {}, false);
  for (const path of [user.app, user.cli, user.support]) assert.ok(message.includes(path));
  assert.deepEqual(await Promise.all([meta, user.exe, user.cli, user.activation].map(read)),
    ['previous install', 'old app', 'custom command', 'active']);
  await assertClean(user);
});
