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
