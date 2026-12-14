import assert from 'node:assert/strict';
import { chmod, mkdir, mkdtemp, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import {
  LINUX_ARCHIVE_ROOT_DIR,
  buildDesktopArchiveCommand,
  normalizeLinuxStagingPermissions,
  resolveDesktopPackagingPlan,
  resolveStagingPaths,
  verifyPackagedHost,
} from './package.mjs';

test('development archives replace local builds while releases distinguish versions and debug builds', () => {
  const archive = (platform, arch, channel, profile, version) => {
    const plan = resolveDesktopPackagingPlan({
      platform, arch, argv: [profile], hasDpkgDebFn: () => false,
      env: { WINDSHARE_INSTALL_CHANNEL: channel, WINDSHARE_PACKAGE_VERSION: version },
    });
    return plan.linux?.archiveName ?? plan.macosConfig.forPayload({}, () => arch).archiveName;
  };
  for (const version of [undefined, '1.2.3.4', '1.2.3.5']) {
    assert.equal(archive('darwin', 'arm64', 'development', 'debug', version),
      'windshare-desktop-dev-darwin-arm64-debug.tar.gz');
  }
  assert.equal(archive('darwin', 'arm64', 'release', 'release', 'v1.2.3.4'),
    'windshare-desktop-v1.2.3.4-darwin-arm64.tar.gz');
  assert.equal(archive('linux', 'x64', 'release', 'release', '1.2.3'),
    'windshare-desktop-v1.2.3-linux-amd64.tar.gz');
  assert.equal(archive('linux', 'x64', 'release', 'debug', '1.2.3'),
    'windshare-desktop-v1.2.3-linux-amd64-debug.tar.gz');
  assert.equal(archive('linux', 'arm64', 'release', 'release', '1.2.3'),
    'windshare-desktop-v1.2.3-linux-arm64.tar.gz');
});

test('packaged host failures retain exit context and only the tail of stderr', () => {
  const verify = result => verifyPackagedHost('windshare', 'stage', () => result);
  verify({ status: 0, stderr: 'warning' });
  assert.throws(() => verify({ status: 7, stderr: `start${'x'.repeat(8192)}missing library\n` }), error => {
    assert.match(error.message, /--host-check.*exit 7/u);
    assert.ok(error.message.endsWith('missing library'));
    assert.ok(error.message.length < 8192);
    return true;
  });
  const timeout = new Error('spawnSync windshare ETIMEDOUT');
  assert.throws(() => verify({ error: timeout, status: null, signal: 'SIGTERM' }), {
    message: /ETIMEDOUT.*SIGTERM/u, cause: timeout,
  });
});

test('macOS packaging uses ad hoc signing for blank identities and trims explicit identities', () => {
  const certificate = 'Developer ID Application: WindShare (TEAMID)';
  for (const [raw, expected] of [
    [undefined, '-'],
    ['', '-'],
    [' \t\n', '-'],
    ['-', '-'],
    [' - ', '-'],
    [`  ${certificate}\n`, certificate],
    ['unknown identity', 'unknown identity'],
  ]) {
    const { macosConfig } = resolveDesktopPackagingPlan({
      platform: 'darwin',
      arch: 'arm64',
      argv: ['release'],
      env: { WINDSHARE_MACOS_SIGN_IDENTITY: raw },
    });
    assert.equal(macosConfig.signingIdentity, expected, `input: ${JSON.stringify(raw)}`);
  }
});

test('desktop packaging planner enforces installer-only Windows packaging and fails fast on invalid outputs or missing ISCC', () => {
  const iscc = 'C:\\Inno\\ISCC.exe';
  const winDefault = resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['debug'],
    env: {},
    rootDir: 'C:\\repo',
    findInnoCompilerFn: () => iscc,
    resolveWindowsSdkFn: () => ({ directory: 'C:\\sdk\\x64' }),
  });
  assert.equal(winDefault.profile, 'debug');
  assert.equal(winDefault.linux, null);
  assert.equal(winDefault.windows.isccPath, iscc);
  assert.equal(winDefault.windows.plan.payloadKind, 'classic');

  const winWithManifest = resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['release', 'cargo'],
    env: {
      WINDSHARE_DESKTOP_ARCHIVE: '   ',
      WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: 'SHA256SUMS-desktop-windows-amd64',
    },
    rootDir: 'C:\\repo',
    findInnoCompilerFn: () => iscc,
    resolveWindowsSdkFn: () => ({ directory: 'C:\\sdk\\x64' }),
  });
  assert.equal(winWithManifest.macosConfig, null);
  assert.deepEqual(winWithManifest.cargo, ['cargo']);
  assert.equal(winWithManifest.checksumManifestName, 'SHA256SUMS-desktop-windows-amd64');

  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['release'],
    env: {},
    rootDir: 'C:\\repo',
    findInnoCompilerFn: () => null,
  }), /ISCC\.exe.*required/u);

  for (const arch of ['ia32', 'other']) {
    assert.throws(() => resolveDesktopPackagingPlan({
      platform: 'win32', arch, argv: ['debug'], env: {}, findInnoCompilerFn: () => iscc,
    }), /Unsupported Windows SDK host architecture/u);
  }

  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'linux', arch: 'riscv64', argv: ['release'], env: {},
  }), /Unsupported Linux architecture/u);

  let invalidDpkgDebProbed = 0;
  let invalidShlibDepsProbed = 0;
  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: { WINDSHARE_RELEASE_VERSION: 'v0.3.2' },
    hasDpkgDebFn: () => {
      invalidDpkgDebProbed += 1;
      return true;
    },
    hasDpkgShlibDepsFn: () => {
      invalidShlibDepsProbed += 1;
      return true;
    },
  }), /WINDSHARE_INSTALL_CHANNEL="release"/u);
  assert.equal(invalidDpkgDebProbed, 0);
  assert.equal(invalidShlibDepsProbed, 0);

  let shlibDepsProbed = 0;
  const linuxDefault = resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: {},
    rootDir: '/repo',
    hasDpkgDebFn: () => false,
    hasDpkgShlibDepsFn: () => {
      shlibDepsProbed += 1;
      return false;
    },
  });
  assert.equal(linuxDefault.linux.archiveName, 'windshare-desktop-dev-linux-amd64-release.tar.gz');
  assert.equal(linuxDefault.linux.debFilename, null);
  assert.equal(linuxDefault.linux.plan.plannedArchiveFilename, 'windshare-desktop-dev-linux-amd64-release.tar.gz');
  assert.equal(linuxDefault.linux.plan.plannedDebFilename, 'windshare-desktop-dev-linux-amd64-release.deb');
  assert.equal(shlibDepsProbed, 0);

  const linuxDebOnly = resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: { WINDSHARE_DESKTOP_ARCHIVE: '0' },
    rootDir: '/repo',
    hasDpkgDebFn: () => true,
  });
  assert.equal(linuxDebOnly.linux.archiveName, null);
  assert.equal(linuxDebOnly.linux.debFilename, 'windshare-desktop-dev-linux-amd64-release.deb');
  assert.equal(linuxDebOnly.linux.plan.plannedArchiveFilename, 'windshare-desktop-dev-linux-amd64-release.tar.gz');

  const linuxStampedRelease = resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'arm64',
    argv: ['release'],
    env: {
      WINDSHARE_INSTALL_CHANNEL: 'release',
      WINDSHARE_RELEASE_VERSION: 'v0.3.2',
      WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: 'SHA256SUMS-desktop-linux-arm64',
    },
    rootDir: '/repo',
    hasDpkgDebFn: () => true,
    hasDpkgShlibDepsFn: () => true,
  });
  assert.equal(linuxStampedRelease.linux.archiveName, 'windshare-desktop-v0.3.2-linux-arm64.tar.gz');
  assert.equal(linuxStampedRelease.linux.debFilename, 'windshare-desktop-v0.3.2-linux-arm64.deb');
  assert.equal(linuxStampedRelease.linux.plan.identity.version, '0.3.2');
  assert.equal(linuxStampedRelease.linux.plan.requireShlibDeps, true);
  assert.equal(linuxStampedRelease.checksumManifestName, 'SHA256SUMS-desktop-linux-arm64');

  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: {
      WINDSHARE_INSTALL_CHANNEL: 'release',
      WINDSHARE_RELEASE_VERSION: 'v0.3.2',
    },
    rootDir: '/repo',
    hasDpkgDebFn: () => false,
    hasDpkgShlibDepsFn: () => true,
  }), /dpkg-deb is required/u);

  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: {
      WINDSHARE_INSTALL_CHANNEL: 'release',
      WINDSHARE_RELEASE_VERSION: 'v0.3.2',
    },
    rootDir: '/repo',
    hasDpkgDebFn: () => true,
    hasDpkgShlibDepsFn: () => false,
  }), /dpkg-shlibdeps is required/u);

  assert.throws(() => resolveDesktopPackagingPlan({
    platform: 'freebsd',
    arch: 'x64',
    argv: ['release'],
    env: {},
  }), /Unsupported desktop platform/u);

  for (const [platform, env, hasDpkgDebFn, pattern] of [
    ['linux', { WINDSHARE_DESKTOP_ARCHIVE: '0' }, () => false, /no enabled outputs.*install dpkg-deb/u],
    ['linux', { WINDSHARE_DESKTOP_ARCHIVE: 'maybe' }, () => true, /must be a boolean/u],
    ['darwin', { WINDSHARE_DESKTOP_ARCHIVE: '0' }, undefined, /no enabled outputs/u],
  ]) {
    assert.throws(() => resolveDesktopPackagingPlan({
      platform,
      arch: platform === 'darwin' ? 'arm64' : 'x64',
      argv: ['release'],
      env,
      rootDir: '/repo',
      ...(hasDpkgDebFn ? { hasDpkgDebFn } : {}),
    }), pattern);
  }

  const winRelease = resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['release'],
    env: {
      WINDSHARE_INSTALL_CHANNEL: 'release',
      WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic',
      WINDSHARE_RELEASE_VERSION: 'v0.3.2',
      WINDSHARE_SIGNING_THUMBPRINT: 'ab'.repeat(20),
      WINDSHARE_SIGNING_TIMESTAMP_URL: 'https://tsa.example.com/rfc3161',
    },
    findInnoCompilerFn: () => iscc,
    resolveWindowsSdkFn: () => ({ directory: 'C:\\sdk\\x64' }),
  });
  assert.equal(winRelease.windows.plan.releaseVersion, 'v0.3.2');
  assert.deepEqual(winRelease.windows.plan.signing, {
    thumbprint: 'ab'.repeat(20), timestampUrl: 'https://tsa.example.com/rfc3161',
  });

  for (const [argv, env, pattern] of [
    [['invalid'], {}, /debug or release/u],
    [['release'], { WINDSHARE_DESKTOP_ARCHIVE: '1' }, /WINDSHARE_DESKTOP_ARCHIVE is not supported on Windows/u],
    [['release'], { WINDSHARE_DESKTOP_ARCHIVE: '0' }, /WINDSHARE_DESKTOP_ARCHIVE is not supported on Windows/u],
    [['release'], { WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: '../escape' }, /Invalid WINDSHARE_DESKTOP_CHECKSUM_MANIFEST/u],
    [['release'], { WINDSHARE_RELEASE_VERSION: 'v0.3.2' }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [['release'], { WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic', WINDSHARE_RELEASE_VERSION: 'v0.3.2', WINDSHARE_SIGNING_THUMBPRINT: 'ab'.repeat(20), WINDSHARE_PACKAGE_PUBLISHER: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [['debug'], { WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic', WINDSHARE_RELEASE_VERSION: 'v0.3.2' }, /requires the "release" profile/u],
  ]) {
    assert.throws(() => resolveDesktopPackagingPlan({
      platform: 'win32',
      arch: 'x64',
      argv,
      env,
      findInnoCompilerFn: () => iscc,
    }), pattern);
  }
});

test('Linux desktop archives stage under one windshare-desktop root while macOS keeps flat entries', async t => {
  const root = await mkdtemp(join(tmpdir(), 'windshare-desktop-archive-cmd-'));
  t.after(() => rm(root, { recursive: true, force: true }));

  const linuxPaths = resolveStagingPaths(root, 'linux');
  assert.equal(linuxPaths.stagingParent, root);
  assert.equal(linuxPaths.staging, join(root, LINUX_ARCHIVE_ROOT_DIR));
  assert.deepEqual(resolveStagingPaths(root, 'darwin'), { stagingParent: root, staging: root });
  assert.deepEqual(resolveStagingPaths(root, 'win32'), { stagingParent: root, staging: root });

  const baseEnv = { PATH: '/usr/bin' };
  const linuxCmd = await buildDesktopArchiveCommand({
    platform: 'linux',
    archive: '/out/windshare-desktop-v0.4.1-linux-amd64.tar.gz',
    ...linuxPaths,
    env: baseEnv,
  });
  assert.deepEqual(linuxCmd.args, [
    '--owner=0', '--group=0', '--numeric-owner',
    '-czf', '/out/windshare-desktop-v0.4.1-linux-amd64.tar.gz',
    '-C', root, '--', LINUX_ARCHIVE_ROOT_DIR,
  ]);
  assert.equal(linuxCmd.env, baseEnv);

  const macStaging = join(root, 'macos');
  await mkdir(macStaging);
  await writeFile(join(macStaging, 'uninstall.sh'), '#!/bin/sh\n');
  await writeFile(join(macStaging, 'README.txt'), 'readme\n');
  await mkdir(join(macStaging, 'WindShare.app'));
  const macCmd = await buildDesktopArchiveCommand({
    platform: 'darwin',
    archive: '/out/windshare-desktop-dev-darwin-arm64-debug.tar.gz',
    stagingParent: macStaging,
    staging: macStaging,
    env: baseEnv,
  });
  assert.deepEqual(macCmd.args, [
    '-czf', '/out/windshare-desktop-dev-darwin-arm64-debug.tar.gz',
    '-C', macStaging, '--', 'README.txt', 'uninstall.sh', 'WindShare.app',
  ]);
  assert.deepEqual(macCmd.env, { ...baseEnv, COPYFILE_DISABLE: '1' });

  if (process.platform === 'linux') {
    await mkdir(linuxPaths.staging, { mode: 0o700 });
    await chmod(linuxPaths.staging, 0o700);
    await writeFile(join(linuxPaths.staging, 'windshare'), 'bin', { mode: 0o600 });
    await writeFile(join(linuxPaths.staging, 'README.txt'), 'doc', { mode: 0o600 });
    await normalizeLinuxStagingPermissions(linuxPaths.staging);
    assert.equal((await stat(linuxPaths.staging)).mode & 0o777, 0o755);
    assert.equal((await stat(join(linuxPaths.staging, 'windshare'))).mode & 0o777, 0o755);
    assert.equal((await stat(join(linuxPaths.staging, 'README.txt'))).mode & 0o777, 0o644);
  }
});
