const CLASSIC_WIN11_CONTEXT_MENU_HINT =
  'On Windows 11, find "Share with WindShare" under "Show more options" (or Shift+Right-click).';

export function escapePascalString(value, label, assertInnoSafe) {
  return assertInnoSafe(value, label).replaceAll("'", "''");
}

export function renderRegistrationHelpers({
  isSparseMsix,
  useDevelopmentRegistration,
  packageName,
  clsid,
  verbKey,
  assertInnoSafe,
}) {
  const escapedPackageName = escapePascalString(packageName, 'packageName', assertInnoSafe);
  const escapedClsid = escapePascalString(clsid, 'clsid', assertInnoSafe);
  const escapedVerbKey = escapePascalString(verbKey, 'verbKey', assertInnoSafe);
  const escapedClassicWin11Hint = escapePascalString(
    CLASSIC_WIN11_CONTEXT_MENU_HINT,
    'classicWin11ContextMenuHint',
    assertInnoSafe,
  );
  const devFlag = useDevelopmentRegistration ? ' -DevelopmentRegistration' : '';
  const registrationRequirement = useDevelopmentRegistration
    ? 'Development Sparse Package registration requires Windows 11 (build 22000+) with Developer Mode enabled.'
    : 'Sparse Package registration requires Windows 11 (build 22000+) and a trusted code-signing certificate.';

  const sharedRegistrationHelpers = `
const
  WINDOWS_11_MIN_MAJOR = 10;
  WINDOWS_11_MIN_BUILD = 22000;

function IsWindows11OrNewer: Boolean;
var
  WinVer: TWindowsVersion;
begin
  GetWindowsVersionEx(WinVer);
  Result := (WinVer.Major > WINDOWS_11_MIN_MAJOR) or
    ((WinVer.Major = WINDOWS_11_MIN_MAJOR) and (WinVer.Build >= WINDOWS_11_MIN_BUILD));
end;

function HasInstalledSparsePackage(const PackageName: String): Boolean;
var
  Subkeys: TArrayOfString;
  Prefix: String;
  I: Integer;
begin
  Result := False;
  Prefix := Lowercase(PackageName + '_');
  if not RegGetSubkeyNames(
    HKEY_CURRENT_USER,
    'Software\\Classes\\Local Settings\\Software\\Microsoft\\Windows\\CurrentVersion\\AppModel\\Repository\\Packages',
    Subkeys
  ) then
    Exit;
  for I := 0 to GetArrayLength(Subkeys) - 1 do
  begin
    if Pos(Prefix, Lowercase(Subkeys[I])) = 1 then
    begin
      Result := True;
      Exit;
    end;
  end;
end;

procedure RemoveClassicContextMenu;
begin
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\CLSID\\{${escapedClsid}}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\AllFilesystemObjects\\shell\\${escapedVerbKey}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\*\\shell\\${escapedVerbKey}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\Directory\\shell\\${escapedVerbKey}');
end;
`;

  if (isSparseMsix) {
    return `${sharedRegistrationHelpers}
const
  SPARSE_REGISTRATION_RECOVERY_NOTE = 'WindShare files were installed without Windows shell integration; re-run Setup to retry registration or uninstall from Installed apps.';
  SPARSE_UNREGISTER_FAILURE_HINT = 'The WindShare Windows 11 shell integration package could not be removed automatically.';

var
  RegistrationFailed: Boolean;

function IsRegistrationFailed: Boolean;
begin
  Result := RegistrationFailed;
end;

function ShouldSkipPage(PageID: Integer): Boolean;
begin
  // Skip the completion page after a post-install registration failure so Setup never
  // presents a green finish screen while returning a non-zero exit code.
  Result := (PageID = wpFinished) and RegistrationFailed;
end;

function ValidateSparsePackagePrerequisites: String;
begin
  Result := '';
  if not WizardIsTaskSelected('contextmenu') then
    Exit;
  if not IsWindows11OrNewer then
  begin
    Result := 'Windows Sparse Package shell integration requires Windows 11 (build 22000 or newer). ' +
      'Uncheck File Explorer integration or use the classic Windows installer.';
  end;
end;

function RunIdentityScript(const ExtraArgs, ActionLabel, FailureHint: String; var ErrorMessage: String): Boolean;
var
  PowerShell, Params: String;
  ResultCode: Integer;
begin
  Result := False;
  ErrorMessage := '';
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -ExecutionPolicy Bypass -File "' + ExpandConstant('{app}\\register-identity.ps1') + '" -InstallDir "' + ExpandConstant('{app}') + '"' + ExtraArgs;
  if not Exec(PowerShell, Params, ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, ResultCode) then
  begin
    ErrorMessage := ActionLabel + ' failed: could not launch Windows PowerShell.';
    Exit;
  end;
  if ResultCode <> 0 then
  begin
    ErrorMessage := ActionLabel + ' failed with exit code ' + IntToStr(ResultCode) + '. ' + FailureHint;
    Exit;
  end;
  Result := True;
end;

function RegisterSparsePackage(var ErrorMessage: String): Boolean;
begin
  Result := RunIdentityScript(
    '${devFlag}',
    'Windows shell registration',
    '${registrationRequirement} ' + SPARSE_REGISTRATION_RECOVERY_NOTE,
    ErrorMessage
  );
  if (not Result) and (Pos(SPARSE_REGISTRATION_RECOVERY_NOTE, ErrorMessage) = 0) then
    ErrorMessage := ErrorMessage + ' ' + SPARSE_REGISTRATION_RECOVERY_NOTE;
end;

function UnregisterSparsePackage(var ErrorMessage: String): Boolean;
var
  PowerShell, Params: String;
  ResultCode: Integer;
begin
  if FileExists(ExpandConstant('{app}\\register-identity.ps1')) and
    FileExists(ExpandConstant('{app}\\identity\\identity.json')) then
  begin
    Result := RunIdentityScript(' -Uninstall', 'Windows shell unregistration', SPARSE_UNREGISTER_FAILURE_HINT, ErrorMessage);
    Exit;
  end;
  Result := False;
  ErrorMessage := '';
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -NonInteractive -Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''${escapedPackageName}'' | Remove-AppxPackage"';
  if not Exec(PowerShell, Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
  begin
    ErrorMessage := 'Windows shell unregistration failed: could not launch Windows PowerShell.';
    Exit;
  end;
  if ResultCode <> 0 then
  begin
    ErrorMessage := 'Windows shell unregistration failed with exit code ' + IntToStr(ResultCode) + '. ' + SPARSE_UNREGISTER_FAILURE_HINT;
    Exit;
  end;
  Result := True;
end;

function UnregisterSparsePackageForUninstall: Boolean;
var
  RegError: String;
  Answer: Integer;
begin
  Result := True;
  if not HasInstalledSparsePackage('${escapedPackageName}') then
    Exit;
  while not UnregisterSparsePackage(RegError) do
  begin
    Log(RegError);
    if UninstallSilent() then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      RegError + #13#10#13#10 +
        'Choose Retry to try again, Abort to cancel uninstall so you can retry later, ' +
        'or Ignore to continue uninstalling WindShare files anyway (Windows shell integration may remain registered).',
      mbError,
      MB_ABORTRETRYIGNORE,
      IDABORT
    );
    if Answer = IDRETRY then
      Continue;
    if Answer = IDIGNORE then
    begin
      Log('User chose to ignore Windows shell unregistration failure and continue uninstall.');
      Exit;
    end;
    Result := False;
    Exit;
  end;
end;

function GetCustomSetupExitCode: Integer;
begin
  if RegistrationFailed then
    Result := 1
  else
    Result := 0;
end;
`;
  }

  return `${sharedRegistrationHelpers}
const
  CLASSIC_WIN11_CONTEXT_MENU_HINT = '${escapedClassicWin11Hint}';

procedure ShowClassicWin11ContextMenuHint;
var
  Caption, ClickFinish: String;
  Delta: Integer;
begin
  if WizardSilent() or (not IsWindows11OrNewer) or (not WizardIsTaskSelected('contextmenu')) then
    Exit;
  Caption := WizardForm.FinishedLabel.Caption;
  if Pos(CLASSIC_WIN11_CONTEXT_MENU_HINT, Caption) > 0 then
    Exit;
  ClickFinish := SetupMessage(msgClickFinish);
  // Insert before "Click Finish to exit Setup." so Inno's trailing newline above RunList stays intact.
  if (ClickFinish <> '') and (Pos(ClickFinish, Caption) > 0) then
    StringChangeEx(Caption, ClickFinish, CLASSIC_WIN11_CONTEXT_MENU_HINT + #13#10#13#10 + ClickFinish, True)
  else
    Caption := TrimRight(Caption) + #13#10#13#10 + CLASSIC_WIN11_CONTEXT_MENU_HINT + #13#10;
  WizardForm.FinishedLabel.Caption := Caption;
  Delta := WizardForm.FinishedLabel.AdjustHeight;
  if Delta <> 0 then
  begin
    WizardForm.RunList.Top := WizardForm.RunList.Top + Delta;
    if WizardForm.RunList.Height > Delta then
      WizardForm.RunList.Height := WizardForm.RunList.Height - Delta;
  end;
  Log('Displayed Windows 11 classic context menu hint on completion page.');
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  // Classic HKCU Explorer verbs sit in Windows 11's "Show more options" submenu; surface a
  // brief completion-page note so users find the entry immediately without extra dialogs.
  if CurPageID = wpFinished then
    ShowClassicWin11ContextMenuHint;
end;

procedure RemoveStaleSparsePackageIfPresent;
var
  PowerShell, Params, MetadataDir: String;
  ResultCode: Integer;
begin
  if not HasInstalledSparsePackage('${escapedPackageName}') then
    Exit;
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -NonInteractive -Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''${escapedPackageName}'' | Remove-AppxPackage"';
  if not Exec(PowerShell, Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
    Log('Warning: could not launch Windows PowerShell to remove stale Sparse Package ${escapedPackageName}.')
  else if ResultCode <> 0 then
    Log('Warning: removing stale Sparse Package ${escapedPackageName} exited with code ' + IntToStr(ResultCode) + '.')
  else
  begin
    // Clean up loose-manifest AppX metadata only after Remove-AppxPackage releases it.
    MetadataDir := ExpandConstant('{app}\\identity\\microsoft.system.package.metadata');
    if DirExists(MetadataDir) and (not DelTree(MetadataDir, True, True, True)) then
      Log('Warning: could not remove stale AppX metadata directory ' + MetadataDir + '.');
  end;
end;
`;
}
