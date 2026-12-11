import assert from 'node:assert/strict';
import { existsSync } from 'node:fs';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { selectNewestSdkTool } from './build-installer.mjs';
import {
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
  windowsPackageMetadata,
  writeWindowsManifests,
} from './metadata.mjs';
import { resolveWindowsPackagingPlan, windowsInstallerFilename } from './plan.mjs';

test('development and release installations have distinct identities', async () => {
  const development = windowsPackageMetadata({ registrationMode: 'sparse-msix', version: '0.1.0.1' });
  const signedDevelopment = windowsPackageMetadata({
    channel: 'development',
    registrationMode: 'sparse-msix',
    sparsePackageMode: 'signed-msix',
    publisher: 'CN=Dev Test Cert',
    version: '0.1.0.1',
  });
  const devDefault = windowsPackageMetadata({ version: '0.1.0.1' });
  const release = windowsPackageMetadata({ channel: 'release', registrationMode: 'sparse-msix', publisher: 'CN=Official Publisher', version: '1.0.0.0' });
  const classicRelease = windowsPackageMetadata({ channel: 'release', registrationMode: 'classic', version: '1.0.0.0' });
  assert.equal(devDefault.registrationMode, 'classic');
  assert.equal(devDefault.sparsePackageMode, null);
  assert.equal(devDefault.publisher, null);
  assert.equal(development.sparsePackageMode, 'development-manifest');
  assert.equal(signedDevelopment.sparsePackageMode, 'signed-msix');
  assert.equal(signedDevelopment.publisher, 'CN=Dev Test Cert');
  assert.equal(release.sparsePackageMode, 'signed-msix');
  assert.equal(classicRelease.sparsePackageMode, null);
  assert.notEqual(development.name, release.name);
  assert.notEqual(development.clsid, release.clsid);
  assert.notEqual(development.publisher, release.publisher);
  assert.notEqual(development.verbKey, release.verbKey);
  assert.notEqual(development.innoAppId, release.innoAppId);
  assert.equal(release.installSubdir, 'WindShare');
  assert.equal(development.installSubdir, 'WindShare Dev');
  // Release and development install directories must remain siblings (never nested).
  assert.equal(development.installSubdir.startsWith(`${release.installSubdir}\\`), false);
  assert.equal(classicRelease.clsid, release.clsid);
  assert.equal(classicRelease.innoAppId, release.innoAppId);
  assert.equal(classicRelease.publisher, null);
  assert.equal(classicRelease.registrationMode, 'classic');
  assert.equal(releaseVersionToWindowsVersion('v0.2.15'), '0.2.15.0');
  assert.equal(resolveFourPartWindowsVersion({ packageVersion: '0.2.15.0', releaseVersion: 'v0.2.15' }), '0.2.15.0');
  assert.throws(
    () => resolveFourPartWindowsVersion({ packageVersion: '1.2.3.4', releaseVersion: 'v0.2.15' }),
    /Conflicting/u,
  );
  for (const badVersion of ['0.2.15', 'v01.2.3', 'v1.2.3.4', 'v1.65536.0']) {
    assert.throws(() => releaseVersionToWindowsVersion(badVersion));
  }
  for (const options of [
    { channel: 'release' },
    { channel: 'release', registrationMode: 'sparse-msix', publisher: 'CN=Official Publisher' },
    { channel: 'release', registrationMode: 'sparse-msix', version: '1.0.0.0' },
    { channel: 'release', registrationMode: 'classic' },
    { channel: 'release', registrationMode: 'classic', version: '1.0.0.0', publisher: 'CN=Unexpected' },
    { registrationMode: 'classic', sparsePackageMode: 'development-manifest', version: '0.1.0.1' },
    { channel: 'release', registrationMode: 'sparse-msix', sparsePackageMode: 'development-manifest', version: '1.0.0.0' },
    { channel: 'development', registrationMode: 'sparse-msix', sparsePackageMode: 'signed-msix', version: '0.1.0.1' },
    { channel: 'development', registrationMode: 'sparse-msix', publisher: 'CN=Unexpected', version: '0.1.0.1' },
    { channel: 'development', registrationMode: 'sparse-msix', sparsePackageMode: 'unknown', version: '0.1.0.1' },
    { registrationMode: 'unknown' },
    { version: '1.0.65536.0' },
    { architecture: 'ia32' },
  ]) {
    assert.throws(() => windowsPackageMetadata(options));
  }

  const stage = await mkdtemp(join(tmpdir(), 'windshare-win-identity-'));
  try {
    const classicDir = join(stage, 'classic');
    await writeWindowsManifests(classicDir, classicRelease);
    assert.equal(existsSync(join(classicDir, 'AppxManifest.xml')), false);
    const classicManifest = await readFile(join(classicDir, 'windshare.manifest'), 'utf8');
    assert.doesNotMatch(classicManifest, /<msix\b/u);
    assert.match(classicManifest, /<longPathAware[^>]*>true<\/longPathAware>/u);

    const signedDir = join(stage, 'signed');
    await writeWindowsManifests(signedDir, release);
    const signedAppx = await readFile(join(signedDir, 'AppxManifest.xml'), 'utf8');
    assert.match(signedAppx, /<DisplayName>WindShare<\/DisplayName>/u);
    assert.match(signedAppx, /<uap:VisualElements\s+AppListEntry="none"\s+DisplayName="WindShare"\s+Description="WindShare"/u);
    assert.match(signedAppx, /<com:SurrogateServer DisplayName="WindShare">/u);
    const signedManifest = await readFile(join(signedDir, 'windshare.manifest'), 'utf8');
    assert.match(signedManifest, /<msix\b[^>]*publisher="CN=Official Publisher"/u);

    const devSparseDir = join(stage, 'dev-sparse');
    await writeWindowsManifests(devSparseDir, development);
    const devAppx = await readFile(join(devSparseDir, 'AppxManifest.xml'), 'utf8');
    assert.match(devAppx, /<DisplayName>WindShare \(Development\)<\/DisplayName>/u);
    assert.match(devAppx, /<uap:VisualElements\s+AppListEntry="none"\s+DisplayName="WindShare \(Development\)"\s+Description="WindShare \(Development\)"/u);
    assert.match(devAppx, /<com:SurrogateServer DisplayName="WindShare \(Development\)">/u);
  } finally {
    await rm(stage, { recursive: true, force: true });
  }
});

test('Windows packaging planner keeps channels, registration modes, signing, and filenames orthogonal', () => {
  const commit = 'a'.repeat(40);
  const devDefault = resolveWindowsPackagingPlan({ channel: 'development' });
  assert.equal(devDefault.config.registrationMode, 'classic');
  assert.equal(devDefault.config.installSubdir, 'WindShare Dev');
  assert.equal(devDefault.explicitVersion, false);

  const devSparse = resolveWindowsPackagingPlan({
    channel: 'development',
    registrationMode: 'sparse-msix',
  });
  assert.equal(devSparse.config.registrationMode, 'sparse-msix');
  assert.equal(devSparse.config.sparsePackageMode, 'development-manifest');
  assert.equal(devSparse.config.installSubdir, 'WindShare Dev');
  assert.equal(devSparse.explicitVersion, false);

  const signedDevSparse = resolveWindowsPackagingPlan({
    channel: 'development',
    registrationMode: 'sparse-msix',
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare CI Test',
  });
  assert.equal(signedDevSparse.config.sparsePackageMode, 'signed-msix');
  assert.equal(signedDevSparse.config.publisher, 'CN=WindShare CI Test');
  assert.equal(signedDevSparse.signingThumbprint, '0123456789ABCDEF');

  const signedRelease = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'sparse-msix',
    releaseVersion: 'v0.4.0',
    releaseCommit: commit,
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare Foundation',
  });
  assert.equal(signedRelease.config.registrationMode, 'sparse-msix');
  assert.equal(signedRelease.config.sparsePackageMode, 'signed-msix');

  assert.equal(
    windowsInstallerFilename({
      releaseVersion: null,
      goArch: 'amd64',
      profile: 'debug',
      channel: 'development',
      registrationMode: 'sparse-msix',
    }),
    'windshare-desktop-windows-amd64-debug-sparse-msix.exe',
  );
  // Unstamped release installers never collide with development filenames.
  assert.equal(
    windowsInstallerFilename({
      releaseVersion: null,
      goArch: 'amd64',
      profile: 'release',
      channel: 'release',
      registrationMode: 'classic',
    }),
    'windshare-desktop-release-windows-amd64-release-classic.exe',
  );

  for (const [options, expectedVersion, expectedProfile] of [
    [{ channel: 'development', packageVersion: '0.3.2.0' }, '0.3.2.0', 'release'],
    [{ channel: 'release', profile: 'release', registrationMode: 'classic', packageVersion: '0.3.2.0' }, '0.3.2.0', 'release'],
    [{ channel: 'release', profile: 'debug', registrationMode: 'classic', packageVersion: '0.3.2.0' }, '0.3.2.0', 'debug'],
  ]) {
    const plan = resolveWindowsPackagingPlan(options);
    assert.equal(plan.config.version, expectedVersion);
    assert.equal(plan.displayVersion, expectedVersion);
    assert.equal(plan.profile, expectedProfile);
    assert.equal(plan.explicitVersion, true);
    assert.equal(plan.releaseStamp, null);
  }
  assert.equal(
    windowsInstallerFilename({
      releaseVersion: null,
      goArch: 'amd64',
      profile: 'debug',
      channel: 'release',
      registrationMode: 'classic',
    }),
    'windshare-desktop-release-windows-amd64-debug-classic.exe',
  );

  const unsignedRelease = resolveWindowsPackagingPlan({
    channel: 'release',
    profile: 'release',
    registrationMode: 'classic',
    releaseVersion: 'v0.3.2',
    releaseCommit: commit,
    architecture: 'x64',
  });
  assert.equal(unsignedRelease.config.registrationMode, 'classic');
  assert.equal(unsignedRelease.config.version, '0.3.2.0');
  assert.equal(unsignedRelease.displayVersion, '0.3.2');
  assert.equal(unsignedRelease.explicitVersion, true);
  assert.deepEqual(unsignedRelease.releaseStamp, { version: 'v0.3.2', commit });
  assert.equal(
    windowsInstallerFilename({
      releaseVersion: unsignedRelease.releaseStamp.version,
      goArch: unsignedRelease.config.goArch,
      profile: unsignedRelease.profile,
      channel: unsignedRelease.config.channel,
      registrationMode: unsignedRelease.config.registrationMode,
    }),
    'windshare-desktop-v0.3.2-windows-amd64.exe',
  );
  assert.equal(
    windowsInstallerFilename({ releaseVersion: null, goArch: 'amd64', profile: 'debug' }),
    'windshare-desktop-windows-amd64-debug.exe',
  );

  for (const options of [
    { channel: 'development', signingThumbprint: '0123456789ABCDEF' },
    { channel: 'release', profile: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: commit, signingThumbprint: '0123456789ABCDEF' },
  ]) {
    const signedClassic = resolveWindowsPackagingPlan(options);
    assert.equal(signedClassic.config.registrationMode, 'classic');
    assert.equal(signedClassic.config.sparsePackageMode, null);
    assert.equal(signedClassic.config.publisher, null);
    assert.equal(signedClassic.signingThumbprint, '0123456789ABCDEF');
  }

  // Official versioned filenames must never be produced for development or debug builds,
  // and filename validation must still check channel/profile/mode when releaseVersion is set.
  for (const [args, pattern] of [
    [{ releaseVersion: 'v0.3.2', goArch: 'amd64', profile: 'release', channel: 'development' }, /requires channel "release"/u],
    [{ releaseVersion: 'v0.3.2', goArch: 'amd64', profile: 'debug', channel: 'release' }, /requires Cargo "release" profile/u],
    [{ releaseVersion: 'v0.3.2', goArch: 'amd64', profile: 'invalid', channel: 'release' }, /Unsupported desktop profile/u],
    [{ releaseVersion: 'v0.3.2', goArch: 'amd64', profile: 'release', channel: 'release', registrationMode: 'unknown' }, /Unsupported Windows registration mode/u],
  ]) {
    assert.throws(() => windowsInstallerFilename(args), pattern);
  }

  // Enforce orthogonal channel/registration/release-stamp invariants without silent downgrades.
  for (const [options, pattern] of [
    [{ channel: 'development', releaseVersion: 'v0.3.2' }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ channel: 'development', releaseVersion: 'v0.3.2', releaseCommit: commit }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ channel: 'development', releaseCommit: commit }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2' }, /requires WINDSHARE_RELEASE_COMMIT/u],
    [{ channel: 'release', registrationMode: 'classic', packageVersion: '0.3.2.0', releaseCommit: commit }, /requires WINDSHARE_RELEASE_VERSION/u],
    [{ channel: 'release', profile: 'debug', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: commit }, /requires the "release" profile/u],
    [{ channel: 'release', releaseVersion: 'v0.3.2', releaseCommit: commit }, /explicit WINDSHARE_WINDOWS_REGISTRATION_MODE/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2', releaseCommit: commit }, /requires both/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2', releaseCommit: commit, signingThumbprint: 'ABCDEF1234' }, /requires both/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2', releaseCommit: commit, publisher: 'CN=WindShare' }, /requires both/u],
    [{ channel: 'development', registrationMode: 'sparse-msix', signingThumbprint: 'ABCDEF1234' }, /requires both/u],
    [{ channel: 'development', registrationMode: 'sparse-msix', publisher: 'CN=WindShare Dev' }, /requires both/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: commit, publisher: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: commit, signingThumbprint: 'ABCDEF1234', publisher: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'development', registrationMode: 'classic', publisher: 'CN=WindShare Dev' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: commit, packageVersion: '9.9.9.0' }, /Conflicting/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', releaseCommit: 'not-a-sha' }, /40-character/u],
  ]) {
    assert.throws(() => resolveWindowsPackagingPlan(options), pattern);
  }
});

test('Windows SDK tool selector picks the newest matching host architecture binary', async () => {
  const sdkStage = await mkdtemp(join(tmpdir(), 'windshare-win-sdk-'));
  try {
    const oldX64 = join(sdkStage, '10.0.19041.0', 'x64');
    const newX64 = join(sdkStage, '10.0.26100.0', 'x64');
    const newArm64 = join(sdkStage, '10.0.26100.0', 'arm64');
    await mkdir(oldX64, { recursive: true });
    await mkdir(newX64, { recursive: true });
    await mkdir(newArm64, { recursive: true });
    await writeFile(join(oldX64, 'signtool.exe'), 'old');
    await writeFile(join(newX64, 'signtool.exe'), 'new-x64');
    await writeFile(join(newArm64, 'signtool.exe'), 'new-arm64');
    assert.equal(selectNewestSdkTool(sdkStage, 'signtool.exe', 'x64'), join(newX64, 'signtool.exe'));
    assert.equal(selectNewestSdkTool(sdkStage, 'signtool.exe', 'arm64'), join(newArm64, 'signtool.exe'));
    assert.equal(selectNewestSdkTool(sdkStage, 'missing.exe', 'x64'), null);
  } finally {
    await rm(sdkStage, { recursive: true, force: true });
  }
});
