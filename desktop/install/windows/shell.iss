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
    'Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages',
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
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\Classes\CLSID\{{#ShellClass}}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\Classes\AllFilesystemObjects\shell\{#ShellVerb}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\Classes\*\shell\{#ShellVerb}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\Classes\Directory\shell\{#ShellVerb}');
end;

#ifdef SparsePackage
var
  RegistrationFailed: Boolean;

function IsRegistrationFailed: Boolean;
begin
  Result := RegistrationFailed;
end;

function RunShellOperation(const Params, Operation: String): Boolean;
var
  ResultCode: Integer;
begin
  Result := Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    '-NoProfile -NonInteractive -ExecutionPolicy Bypass ' + Params,
    ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, ResultCode) and (ResultCode = 0);
  Log('event=desktop_shell app=' + DesktopAppId + ' operation=' + Operation +
    ' result=' + IntToStr(ResultCode) + ' success=' + IntToStr(Ord(Result)));
end;

function IdentityCommand: String;
begin
  Result := '-File "' + ExpandConstant('{app}\register-identity.ps1') +
    '" -InstallDir "' + ExpandConstant('{app}') + '"';
end;

function RegisterSparsePackage: Boolean;
begin
#ifdef DevelopmentRegistration
  Result := RunShellOperation(IdentityCommand + ' -DevelopmentRegistration', 'register_dev');
#else
  Result := RunShellOperation(IdentityCommand, 'register');
#endif
end;

function UnregisterSparsePackage: Boolean;
begin
  Result := True;
  if not HasInstalledSparsePackage('{#PackageName}') then
    Exit;
  if FileExists(ExpandConstant('{app}\register-identity.ps1')) and
     FileExists(ExpandConstant('{app}\identity\identity.json')) then
    Result := RunShellOperation(IdentityCommand + ' -Uninstall', 'unregister')
  else
    Result := RunShellOperation('-Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''{#PackageName}'' | Remove-AppxPackage"', 'unregister_fallback');
end;

function UnregisterSparsePackageForUninstall: Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while not UnregisterSparsePackage do
  begin
    if UninstallSilent then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      CustomMessage('CannotUnregister') + #13#10#13#10 + CustomMessage('RemoveAnyway'),
      mbError, MB_ABORTRETRYIGNORE, IDABORT);
    if Answer = IDRETRY then
      Continue;
    if Answer = IDIGNORE then
    begin
      Log('event=desktop_shell_removal_skipped app=' + DesktopAppId);
      Exit;
    end;
    Result := False;
    Exit;
  end;
end;

function GetCustomSetupExitCode: Integer;
begin
  Result := Ord(RegistrationFailed);
end;

#else
procedure ShowClassicWin11ContextMenuHint;
var
  Caption, ClickFinish: String;
  Delta: Integer;
begin
  if WizardSilent() or (not IsWindows11OrNewer) or (not WizardIsTaskSelected('contextmenu')) then
    Exit;
  Caption := WizardForm.FinishedLabel.Caption;
  if Pos(CustomMessage('ClassicHint'), Caption) > 0 then
    Exit;
  ClickFinish := SetupMessage(msgClickFinish);
  // Insert before "Click Finish to exit Setup." so Inno's trailing newline above RunList stays intact.
  if (ClickFinish <> '') and (Pos(ClickFinish, Caption) > 0) then
    StringChangeEx(Caption, ClickFinish, CustomMessage('ClassicHint') + #13#10#13#10 + ClickFinish, True)
  else
    Caption := TrimRight(Caption) + #13#10#13#10 + CustomMessage('ClassicHint') + #13#10;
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

procedure RemoveStaleSparsePackageIfPresent;
var
  PowerShell, Params, MetadataDir: String;
  ResultCode: Integer;
begin
  if not HasInstalledSparsePackage('{#PackageName}') then
    Exit;
  PowerShell := ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe');
  Params := '-NoProfile -NonInteractive -Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''{#PackageName}'' | Remove-AppxPackage"';
  if not Exec(PowerShell, Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
    Log('Warning: could not launch Windows PowerShell to remove stale Sparse Package {#PackageName}.')
  else if ResultCode <> 0 then
    Log('Warning: removing stale Sparse Package {#PackageName} exited with code ' + IntToStr(ResultCode) + '.')
  else
  begin
    // Clean up loose-manifest AppX metadata only after Remove-AppxPackage releases it.
    MetadataDir := ExpandConstant('{app}\identity\microsoft.system.package.metadata');
    if DirExists(MetadataDir) and (not DelTree(MetadataDir, True, True, True)) then
      Log('Warning: could not remove stale AppX metadata directory ' + MetadataDir + '.');
  end;
end;
#endif
