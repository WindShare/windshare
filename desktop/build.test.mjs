import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { chmod, copyFile, mkdir, mkdtemp, readFile, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { desktopArtifacts } from './build.mjs';
import { resolveDesktopPackagingPlan } from './package.mjs';
import {
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
  windowsPackageMetadata,
  writeWindowsManifests,
} from './install/windows/metadata.mjs';
import { resolveWindowsPackagingPlan, windowsInstallerFilename } from './install/windows/plan.mjs';
import { selectNewestSdkTool } from './install/windows/build-installer.mjs';
import { renderInnoScript } from './install/windows/inno.mjs';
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

const desktopDir = dirname(fileURLToPath(import.meta.url));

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

test('Windows packaging planner, SDK selector, and Inno Setup renderer keep channels and modes orthogonal', async () => {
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

  const classicIss = renderInnoScript({
    config: unsignedRelease.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: unsignedRelease.displayVersion,
  });
  assert.match(classicIss, /^PrivilegesRequired=lowest$/mu);
  assert.match(classicIss, /^ArchitecturesAllowed=x64compatible$/mu);
  assert.match(classicIss, /^ArchitecturesInstallIn64BitMode=x64compatible$/mu);
  assert.match(classicIss, /^ChangesAssociations=yes$/mu);
  assert.match(classicIss, /^ChangesEnvironment=yes$/mu);
  assert.match(classicIss, /^CloseApplications=no$/mu);
  assert.match(classicIss, /^CloseApplicationsFilter=windshare\.exe,wind\.exe$/mu);
  assert.match(classicIss, /^DefaultDirName=\{localappdata\}\\Programs\\WindShare$/mu);
  assert.match(classicIss, /^AppId=\{\{4B8359A6-9125-42F7-B7C5-8E77492E8C0B\}$/mu);
  assert.match(classicIss, /Name: "desktopicon";.*Flags: unchecked/u);
  assert.doesNotMatch(classicIss, /^LicenseFile=/mu);
  // Under PrivilegesRequired=lowest, restartreplace/uninsrestartdelete have no effect;
  // locked DLL swaps must use NTFS rename-aside and never ask Restart Manager to kill Explorer.
  assert.doesNotMatch(classicIss, /restartreplace|uninsrestartdelete/u);
  assert.match(classicIss, /windshare_shell\.dll.*BeforeInstall: MoveAsideLockedShellDll/u);
  assert.match(classicIss, /EvacuateLockedShellDllForUninstall/u);
  assert.match(classicIss, /function SameVolume\(/u);
  assert.match(classicIss, /procedure CollectOsTempDirs\(/u);
  assert.match(classicIss, /AddUniqueDir\(Dirs, ExpandConstant\('\{localappdata\}\\Temp'\)\);/u);
  assert.match(classicIss, /AddUniqueDir\(Dirs, GetEnv\('TEMP'\)\);/u);
  assert.match(classicIss, /AddUniqueDir\(Dirs, GetEnv\('TMP'\)\);/u);
  assert.match(classicIss, /function TryEvacuateToTempDir\(/u);
  // Cross-volume uninstall must never evacuate locked DLLs into {app}'s parent directory (e.g. D:\).
  assert.doesNotMatch(classicIss, /ParentDir|ExtractFileDir\(RemoveBackslashUnlessRoot\(AppDir\)\)/u);
  assert.match(classicIss, /function InitializeUninstall\(\): Boolean;/u);
  assert.match(classicIss, /IsFileInUse\(AddBackslash\(AppDir\) \+ 'wind\.exe'\)/u);
  assert.match(classicIss, /FILE_SHARE_READ_FLAG or FILE_SHARE_DELETE_FLAG/u);
  assert.match(classicIss, /DLLGetLastError = ERROR_SHARING_VIOLATION_CODE/u);
  assert.match(classicIss, /ExpandEnvironmentStringsW/u);
  assert.match(classicIss, /wind\.exe/u);
  assert.match(classicIss, /NOTICE/u);
  assert.match(classicIss, /THIRD_PARTY_LICENSES/u);
  assert.match(classicIss, /Software\\Classes\\CLSID\\\{\{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1\}\\InprocServer32/u);
  assert.match(classicIss, /ValueName: "ThreadingModel"; ValueData: "Apartment"/u);
  assert.match(classicIss, /Software\\Classes\\AllFilesystemObjects\\shell\\WindShare\.Share.*ExplorerCommandHandler.*\{\{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1\}/u);
  assert.match(classicIss, /Software\\Classes\\AllFilesystemObjects\\shell\\WindShare\.Share.*MultiSelectModel.*Player/u);
  assert.match(classicIss, /RemoveStaleSparsePackageIfPresent/u);
  assert.match(classicIss, /Type: filesandordirs; Name: "\{app\}\\identity\\microsoft\.system\.package\.metadata"/u);
  assert.match(classicIss, /DelTree\(MetadataDir, True, True, True\)/u);
  assert.match(classicIss, /if CurUninstallStep = usUninstall then[\s\S]*RemoveStaleSparsePackageIfPresent;\s+RemoveClassicContextMenu;/u);
  // PATH cleanup must be ownership-scoped on modify/shared-dir uninstall while pruning
  // dangling entries when uninstall removes {app} completely.
  assert.doesNotMatch(classicIss, /RemoveDirFromUserPath\(ExpandConstant\('\{app\}'\)\)/u);
  assert.match(classicIss, /UNINSTALL_REG_SUBKEY = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\\{4B8359A6-9125-42F7-B7C5-8E77492E8C0B\}_is1';/u);
  assert.match(classicIss, /MANAGED_PATH_VALUE_NAME = 'WindShareManagedPathDir';/u);
  assert.match(classicIss, /if CurStep = ssInstall then[\s\S]*ManagedUserPathDir := LoadManagedUserPathDir/u);
  assert.match(classicIss, /ReconcileUserPath\(ExpandConstant\('\{app\}'\), WizardIsTaskSelected\('addtopath'\)\);/u);
  assert.match(classicIss, /if CurUninstallStep = usUninstall then[\s\S]*ManagedUserPathDir := LoadManagedUserPathDir;/u);
  assert.match(classicIss, /else if CurUninstallStep = usPostUninstall then[\s\S]*RemoveUserPathOnUninstall\(ExpandConstant\('\{app\}'\)\);/u);
  assert.match(classicIss, /procedure RemoveUserPathOnUninstall\(const AppDir: String\);[\s\S]*if RemoveDir\(AppDir\) then[\s\S]*if DirExists\(AppDir\) then[\s\S]*else if UserPathContainsDir\(AppDir\) then[\s\S]*RemoveDirFromUserPath\(AppDir\)/u);
  assert.match(classicIss, /RegWriteExpandStringValue/u);
  assert.match(classicIss, /^SetupIconFile=C:\\stage\\windshare-app\.ico$/mu);
  assert.doesNotMatch(classicIss, /Source:.*windshare-app\.ico/u);
  assert.doesNotMatch(classicIss, /DestDir: "\{app\}\\identity"/u);
  assert.doesNotMatch(classicIss, /identity\.msix/u);
  assert.doesNotMatch(classicIss, /register-identity\.ps1/u);

  const devClassicIss = renderInnoScript({
    config: devDefault.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-windows-amd64-debug',
    displayVersion: devDefault.displayVersion,
  });
  assert.match(devClassicIss, /UNINSTALL_REG_SUBKEY = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\\{9A4C1F58-53D4-4A6D-94B0-2D6B8E5B31C2\}_is1';/u);

  const noCliIss = renderInnoScript({
    config: unsignedRelease.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: unsignedRelease.displayVersion,
    includeCli: false,
  });
  assert.doesNotMatch(noCliIss, /addtopath|ReconcileUserPath|RemoveUserPathOnUninstall/u);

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
  const signedIss = renderInnoScript({
    config: signedRelease.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.4.0-windows-amd64',
    displayVersion: signedRelease.displayVersion,
  });
  assert.match(signedIss, /Source: "C:\\stage\\identity\.msix"; DestDir: "\{app\}"/u);
  assert.match(signedIss, /Source: "C:\\stage\\identity\\identity\.json"; DestDir: "\{app\}\\identity"/u);
  assert.match(signedIss, /Source: "C:\\stage\\Assets\\\*\.png"; DestDir: "\{app\}\\Assets"/u);
  assert.doesNotMatch(signedIss, /Source:.*windshare-app\.ico/u);
  assert.doesNotMatch(signedIss, /Source:.*identity\\\*/u);
  assert.doesNotMatch(signedIss, /Source:.*AppxManifest\.xml/u);
  assert.doesNotMatch(signedIss, /Source:.*Assets\\\*"/u);
  assert.match(signedIss, /resources\.pri/u);
  assert.match(signedIss, /register-identity\.ps1/u);
  assert.match(signedIss, /Description: "Register File Explorer context menu and Windows Share"/u);
  assert.doesNotMatch(signedIss, /Windows package identity/u);
  // Sparse MSIX validates Windows 11 before copying files, skips the finish page and post-install
  // launch on registration failure, keeps registration vs unregistration failure copy distinct,
  // and gates uninstall removal on HasInstalledSparsePackage with Abort on failure.
  assert.match(signedIss, /Check: not IsRegistrationFailed$/mu);
  assert.match(signedIss, /function HasInstalledSparsePackage\(/u);
  assert.match(signedIss, /function PrepareToInstall\(/u);
  assert.match(signedIss, /function ShouldSkipPage\(PageID: Integer\): Boolean;/u);
  assert.match(signedIss, /Result := \(PageID = wpFinished\) and RegistrationFailed;/u);
  assert.match(signedIss, /function RunIdentityScript\(/u);
  assert.match(signedIss, /function RegisterSparsePackage\(/u);
  assert.match(signedIss, /function UnregisterSparsePackage\(/u);
  assert.match(signedIss, /function UnregisterSparsePackageForUninstall: Boolean;/u);
  assert.match(signedIss, /MB_ABORTRETRYIGNORE/u);
  assert.match(signedIss, /if not UnregisterSparsePackageForUninstall then\s+Abort;/u);
  assert.match(signedIss, /Type: filesandordirs; Name: "\{app\}\\identity\\microsoft\.system\.package\.metadata"/u);
  assert.match(signedIss, /function GetCustomSetupExitCode: Integer;/u);
  assert.doesNotMatch(signedIss, /RaiseException/u);
  assert.doesNotMatch(signedIss, /^\[UninstallRun\]/mu);
  // Unregistration helper must never tell users that removing a package requires a certificate or Developer Mode.
  const unregisterFn = signedIss.slice(
    signedIss.indexOf('function UnregisterSparsePackage('),
    signedIss.indexOf('function GetCustomSetupExitCode'),
  );
  assert.doesNotMatch(unregisterFn, /trusted certificate|Developer Mode/u);
  // Sparse MSIX must not wipe classic HKCU entries in [Registry] before RegisterSparsePackage runs;
  // it removes them only after registration succeeds, on explicit opt-out, or during uninstall.
  assert.doesNotMatch(signedIss, /^\[Registry\]$/mu);
  assert.match(signedIss, /procedure RemoveClassicContextMenu;[\s\S]*Software\\Classes\\CLSID\\\{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1\}[\s\S]*Software\\Classes\\AllFilesystemObjects\\shell\\WindShare\.Share/u);
  assert.match(signedIss, /if RegisterSparsePackage\(RegError\) then[\s\S]*RemoveClassicContextMenu\s+else/u);
  assert.match(signedIss, /if not RegistrationFailed then\s+RemoveClassicContextMenu;/u);
  assert.match(signedIss, /if not UnregisterSparsePackageForUninstall then\s+Abort;\s+RemoveClassicContextMenu;/u);
  assert.doesNotMatch(signedIss, /-DevelopmentRegistration/u);
  assert.match(signedIss, /trusted code-signing certificate/u);
  assert.doesNotMatch(signedIss, /Developer Mode/u);

  const devSparseIss = renderInnoScript({
    config: devSparse.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-windows-amd64-debug-sparse-msix',
    displayVersion: devSparse.displayVersion,
  });
  assert.match(devSparseIss, /-DevelopmentRegistration/u);
  assert.match(devSparseIss, /Developer Mode enabled/u);
  assert.doesNotMatch(devSparseIss, /trusted code-signing certificate/u);
  assert.match(devSparseIss, /Source: "C:\\stage\\identity\\AppxManifest\.xml"; DestDir: "\{app\}\\identity"/u);
  assert.match(devSparseIss, /Source: "C:\\stage\\identity\\identity\.json"; DestDir: "\{app\}\\identity"/u);
  assert.match(devSparseIss, /Source: "C:\\stage\\Assets\\\*\.png"; DestDir: "\{app\}\\Assets"/u);
  assert.doesNotMatch(devSparseIss, /identity\.msix/u);
  assert.doesNotMatch(devSparseIss, /Source:.*windshare-app\.ico/u);

  const signedDevSparseIss = renderInnoScript({
    config: signedDevSparse.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-windows-amd64-debug-sparse-msix',
    displayVersion: signedDevSparse.displayVersion,
  });
  assert.doesNotMatch(signedDevSparseIss, /-DevelopmentRegistration/u);
  assert.match(signedDevSparseIss, /Source: "C:\\stage\\identity\.msix"; DestDir: "\{app\}"/u);
  assert.doesNotMatch(signedDevSparseIss, /Source:.*AppxManifest\.xml/u);
  assert.doesNotMatch(classicIss, /Check: not IsRegistrationFailed/u);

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
