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

  const noCliIss = renderInnoScript({
    config: classicPlan.config,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop-v0.3.2-windows-amd64',
    displayVersion: classicPlan.displayVersion,
    includeCli: false,
  });
  assert.match(noCliIss, /^CloseApplications=no$/mu);
  assert.match(noCliIss, /^CloseApplicationsFilter=windshare\.exe$/mu);
  assert.doesNotMatch(noCliIss, /wind\.exe/u);
  assert.match(noCliIss, /'WindShare is currently running\. Close WindShare before installing/u);
  assert.match(noCliIss, /'WindShare is currently running\. Close WindShare before uninstalling/u);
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
});
