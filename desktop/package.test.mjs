import assert from 'node:assert/strict';
import test from 'node:test';
import { resolveDesktopPackagingPlan } from './package.mjs';

test('desktop packaging planner enforces installer-only Windows packaging and fails fast on invalid outputs or missing ISCC', () => {
  const iscc = 'C:\\Inno\\ISCC.exe';
  const winDefault = resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['debug'],
    env: {},
    rootDir: 'C:\\repo',
    findInnoCompilerFn: () => iscc,
  });
  assert.equal(winDefault.profile, 'debug');
  assert.equal(winDefault.includeArchive, false);
  assert.equal(winDefault.includeDeb, false);
  assert.equal(winDefault.isccPath, iscc);
  assert.equal(winDefault.windowsConfig.registrationMode, 'classic');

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
  });
  assert.equal(winWithManifest.includeArchive, false);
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

  const linuxDefault = resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: {},
    rootDir: '/repo',
    hasDpkgDebFn: () => false,
  });
  assert.equal(linuxDefault.includeArchive, true);
  assert.equal(linuxDefault.includeDeb, false);

  const linuxDebOnly = resolveDesktopPackagingPlan({
    platform: 'linux',
    arch: 'x64',
    argv: ['release'],
    env: { WINDSHARE_DESKTOP_ARCHIVE: '0' },
    rootDir: '/repo',
    hasDpkgDebFn: () => true,
  });
  assert.equal(linuxDebOnly.includeArchive, false);
  assert.equal(linuxDebOnly.includeDeb, true);

  for (const [platform, env, hasDpkgDebFn, pattern] of [
    ['linux', { WINDSHARE_DESKTOP_ARCHIVE: '0' }, () => false, /no enabled outputs/u],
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

  const commit = 'b'.repeat(40);
  const winRelease = resolveDesktopPackagingPlan({
    platform: 'win32',
    arch: 'x64',
    argv: ['release'],
    env: {
      WINDSHARE_INSTALL_CHANNEL: 'release',
      WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic',
      WINDSHARE_RELEASE_VERSION: 'v0.3.2',
      WINDSHARE_RELEASE_COMMIT: commit,
      WINDSHARE_SIGNING_THUMBPRINT: 'ABCDEF1234',
    },
    findInnoCompilerFn: () => iscc,
  });
  assert.deepEqual(winRelease.windowsPlan.releaseStamp, { version: 'v0.3.2', commit });
  assert.equal(winRelease.windowsPlan.signingThumbprint, 'ABCDEF1234');

  for (const [argv, env, pattern] of [
    [['invalid'], {}, /debug or release/u],
    [['release'], { WINDSHARE_DESKTOP_ARCHIVE: '1' }, /WINDSHARE_DESKTOP_ARCHIVE is not supported on Windows/u],
    [['release'], { WINDSHARE_DESKTOP_ARCHIVE: '0' }, /WINDSHARE_DESKTOP_ARCHIVE is not supported on Windows/u],
    [['release'], { WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: '../escape' }, /Invalid WINDSHARE_DESKTOP_CHECKSUM_MANIFEST/u],
    [['release'], { WINDSHARE_RELEASE_VERSION: 'v0.3.2' }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [['release'], { WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic', WINDSHARE_RELEASE_VERSION: 'v0.3.2' }, /requires WINDSHARE_RELEASE_COMMIT/u],
    [['release'], { WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic', WINDSHARE_RELEASE_VERSION: 'v0.3.2', WINDSHARE_RELEASE_COMMIT: commit, WINDSHARE_SIGNING_THUMBPRINT: 'ABCDEF1234', WINDSHARE_PACKAGE_PUBLISHER: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [['debug'], { WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_WINDOWS_REGISTRATION_MODE: 'classic', WINDSHARE_RELEASE_VERSION: 'v0.3.2', WINDSHARE_RELEASE_COMMIT: commit }, /requires the "release" profile/u],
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
