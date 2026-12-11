import test from 'node:test';
import assert from 'node:assert/strict';
import { renderInnoScript } from './inno.mjs';
import { resolveWindowsPackagingPlan } from './plan.mjs';

const TEST_COMMIT = '0123456789abcdef0123456789abcdef01234567';

test('Inno Setup disables Restart Manager auto-close and shares running-app guard across install and uninstall', () => {
  const classicPlan = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'classic',
    releaseVersion: 'v0.3.2',
    releaseCommit: TEST_COMMIT,
  });
  const classicIss = renderInnoScript({
    config: classicPlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: classicPlan.displayVersion,
  });

  assert.match(classicIss, /^CloseApplications=no$/mu);
  assert.match(classicIss, /^CloseApplicationsFilter=windshare\.exe,wind\.exe$/mu);
  assert.match(classicIss, /^RestartApplications=no$/mu);
  assert.equal((classicIss.match(/function PrepareToInstall\(/gu) ?? []).length, 1);
  assert.match(
    classicIss,
    /function WaitForRunningAppFiles\(const AppDir, Prompt: String; const Silent: Boolean\): Boolean;/u,
  );
  assert.match(
    classicIss,
    /function PrepareToInstall\(var NeedsRestart: Boolean\): String;[\s\S]*WaitForRunningAppFiles\(ExpandConstant\('\{app\}'\),.*before installing.*WizardSilent\(\)\)/u,
  );
  assert.match(
    classicIss,
    /function InitializeUninstall\(\): Boolean;[\s\S]*WaitForRunningAppFiles\(ExpandConstant\('\{app\}'\),.*before uninstalling.*UninstallSilent\(\)\)/u,
  );
});

test('Sparse MSIX PrepareToInstall validates Windows 11 prerequisites before checking running app files', () => {
  const sparsePlan = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'sparse-msix',
    releaseVersion: 'v0.4.0',
    releaseCommit: TEST_COMMIT,
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare Foundation',
  });
  const sparseIss = renderInnoScript({
    config: sparsePlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.4.0-windows-amd64',
    displayVersion: sparsePlan.displayVersion,
  });

  assert.equal((sparseIss.match(/function PrepareToInstall\(/gu) ?? []).length, 1);
  assert.match(sparseIss, /function ValidateSparsePackagePrerequisites: String;/u);
  assert.match(
    sparseIss,
    /function PrepareToInstall\(var NeedsRestart: Boolean\): String;[\s\S]*ValidateSparsePackagePrerequisites[\s\S]*WaitForRunningAppFiles\(/u,
  );
  assert.match(sparseIss, /function IsWindows11OrNewer: Boolean;/u);
  assert.match(
    sparseIss,
    /function ValidateSparsePackagePrerequisites: String;[\s\S]*if not IsWindows11OrNewer then/u,
  );
  assert.doesNotMatch(sparseIss, /CLASSIC_WIN11_CONTEXT_MENU_HINT|ShowClassicWin11ContextMenuHint|procedure CurPageChanged\(/u);
});

test('Classic installer surfaces Windows 11 context-menu hint on wpFinished only when interactive and task-selected', () => {
  const classicPlan = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'classic',
    releaseVersion: 'v0.3.2',
    releaseCommit: TEST_COMMIT,
  });
  const classicIss = renderInnoScript({
    config: classicPlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: classicPlan.displayVersion,
  });

  assert.equal((classicIss.match(/procedure CurPageChanged\(/gu) ?? []).length, 1);
  assert.match(classicIss, /WINDOWS_11_MIN_MAJOR = 10;/u);
  assert.match(classicIss, /WINDOWS_11_MIN_BUILD = 22000;/u);
  assert.match(classicIss, /function IsWindows11OrNewer: Boolean;/u);
  assert.match(
    classicIss,
    /CLASSIC_WIN11_CONTEXT_MENU_HINT = 'On Windows 11, find "Share with WindShare" under "Show more options" \(or Shift\+Right-click\)\.';/u,
  );
  assert.match(
    classicIss,
    /procedure ShowClassicWin11ContextMenuHint;[\s\S]*if WizardSilent\(\) or \(not IsWindows11OrNewer\) or \(not WizardIsTaskSelected\('contextmenu'\)\) then\s+Exit;[\s\S]*WizardForm\.FinishedLabel\.AdjustHeight;[\s\S]*WizardForm\.RunList\.Top := WizardForm\.RunList\.Top \+ Delta;/u,
  );
  assert.match(
    classicIss,
    /procedure CurPageChanged\(CurPageID: Integer\);[\s\S]*if CurPageID = wpFinished then\s+ShowClassicWin11ContextMenuHint;/u,
  );
});

test('Inno Setup owns WM_SETTINGCHANGE("Environment") broadcasts uniformly across install and uninstall', () => {
  const classicPlan = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'classic',
    releaseVersion: 'v0.3.2',
    releaseCommit: TEST_COMMIT,
  });
  const classicIss = renderInnoScript({
    config: classicPlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: classicPlan.displayVersion,
  });

  // Built-in ChangesEnvironment must stay disabled so uninstall never fires a premature broadcast
  // inside PerformUninstall before usPostUninstall mutates HKCU\Environment\Path.
  assert.match(classicIss, /^ChangesEnvironment=no$/mu);
  assert.match(classicIss, /ENV_BROADCAST_SECTION = 'Environment';/u);
  assert.match(classicIss, /ENV_BROADCAST_HWND = \$FFFF;/u);
  assert.match(classicIss, /WM_SETTINGCHANGE_MSG = \$001A;/u);
  assert.match(classicIss, /SMTO_ABORTIFHUNG_FLAG = \$0002;/u);
  assert.match(classicIss, /ENV_BROADCAST_TIMEOUT_MS = 5000;/u);
  assert.match(
    classicIss,
    /function SendMessageTimeoutW\([\s\S]*external 'SendMessageTimeoutW@user32\.dll stdcall';/u,
  );
  // Never use unbounded SendBroadcastMessage or PostBroadcastMessage/SendBroadcastNotifyMessage.
  assert.doesNotMatch(classicIss, /SendBroadcastMessage|PostBroadcastMessage|SendBroadcastNotifyMessage/u);
  assert.match(
    classicIss,
    /procedure BroadcastEnvironmentChange;[\s\S]*SendMessageTimeoutW\(\s*ENV_BROADCAST_HWND,\s*WM_SETTINGCHANGE_MSG,\s*0,\s*ENV_BROADCAST_SECTION,\s*SMTO_ABORTIFHUNG_FLAG,\s*ENV_BROADCAST_TIMEOUT_MS,\s*MsgResult\s*\)/u,
  );
  assert.match(
    classicIss,
    /function RemoveDirFromUserPath\(const Dir: String; var Removed: Boolean\): Boolean;[\s\S]*Removed := Result;/u,
  );

  // Both install reconciliation and post-uninstall cleanup must broadcast only when PATH changed.
  const reconcileFn = classicIss.slice(
    classicIss.indexOf('procedure ReconcileUserPath('),
    classicIss.indexOf('procedure RemoveUserPathOnUninstall('),
  );
  assert.match(reconcileFn, /PathChanged := False;/u);
  assert.match(reconcileFn, /if PathChanged then\s+BroadcastEnvironmentChange;/u);

  const removeUninstallFn = classicIss.slice(
    classicIss.indexOf('procedure RemoveUserPathOnUninstall('),
    classicIss.indexOf('function SameVolume('),
  );
  assert.match(removeUninstallFn, /PathChanged := False;/u);
  assert.match(removeUninstallFn, /if PathChanged then\s+BroadcastEnvironmentChange;/u);

  const sparsePlan = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'sparse-msix',
    releaseVersion: 'v0.4.0',
    releaseCommit: TEST_COMMIT,
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare Foundation',
  });
  const sparseIss = renderInnoScript({
    config: sparsePlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.4.0-windows-amd64',
    displayVersion: sparsePlan.displayVersion,
  });
  assert.match(sparseIss, /^ChangesEnvironment=no$/mu);
  assert.match(sparseIss, /procedure BroadcastEnvironmentChange;/u);
});

test('Inno Setup renderer keeps classic, signed sparse-msix, and development sparse-msix scripts orthogonal', () => {
  const devDefault = resolveWindowsPackagingPlan({ channel: 'development' });
  const devSparse = resolveWindowsPackagingPlan({
    channel: 'development',
    registrationMode: 'sparse-msix',
  });
  const signedDevSparse = resolveWindowsPackagingPlan({
    channel: 'development',
    registrationMode: 'sparse-msix',
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare CI Test',
  });
  const unsignedRelease = resolveWindowsPackagingPlan({
    channel: 'release',
    profile: 'release',
    registrationMode: 'classic',
    releaseVersion: 'v0.3.2',
    releaseCommit: TEST_COMMIT,
    architecture: 'x64',
  });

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
  assert.match(classicIss, /^ChangesEnvironment=no$/mu);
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
  assert.match(classicIss, /procedure RemoveUserPathOnUninstall\(const AppDir: String\);[\s\S]*if RemoveDir\(AppDir\) then[\s\S]*if DirExists\(AppDir\) then[\s\S]*else if UserPathContainsDir\(AppDir\) then[\s\S]*RemoveDirFromUserPath\(AppDir, Removed\)/u);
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

  const signedRelease = resolveWindowsPackagingPlan({
    channel: 'release',
    registrationMode: 'sparse-msix',
    releaseVersion: 'v0.4.0',
    releaseCommit: TEST_COMMIT,
    signingThumbprint: '0123456789ABCDEF',
    publisher: 'CN=WindShare Foundation',
  });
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
});
