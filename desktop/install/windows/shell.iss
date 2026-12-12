const
  IdentityName = '{#PackageName}';
  PackageMode = '{#InstallerMode}';
  ContextMenuTask = 'contextmenu';
  CommandId = '{{#ShellClass}}';
  ClassPath = 'Software\Classes\CLSID\{{#ShellClass}}';
  VerbPath = 'Software\Classes\AllFilesystemObjects\shell\{#ShellVerb}';
  WINDOWS_11_MIN_MAJOR = 10;
  WINDOWS_11_MIN_BUILD = 22000;

function NativeWindowsArchitecture: String;
begin
  case ProcessorArchitecture of
    paX64: Result := 'x64';
    paArm64: Result := 'arm64';
  else
    Result := 'unknown';
  end;
end;

function CanOfferContextMenu: Boolean;
begin
  // Classic loads inside native Explorer. Sparse packages use a COM surrogate.
  Result := (PackageMode <> 'classic') or (NativeWindowsArchitecture = ShellArchitecture);
end;

function EffectiveIntegrationMode: String;
begin
  // Persist the effective mode so recovery replays the previous generation's
  // selection even if the installer performing recovery has a different architecture.
  Result := 'none';
  if not CanOfferContextMenu then
    Log('event=desktop_integration_skipped app=' + DesktopAppId +
      ' mode=classic reason=architecture_mismatch shell=' + ShellArchitecture + ' os=' + NativeWindowsArchitecture)
  else if WizardIsTaskSelected(ContextMenuTask) then
    Result := PackageMode;
end;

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

function RemoveKey(const Key: String): Boolean;
begin
  Result := not RegKeyExists(HKCU, Key) or RegDeleteKeyIncludingSubkeys(HKCU, Key);
end;

function RemoveClassic: Boolean;
begin
  Result := RemoveKey(VerbPath) and RemoveKey(ClassPath);
end;

function RegisterClassic(const Dir: String): Boolean;
var
  Server: String;
begin
  // Publish the verb last so a new registration never points at an incomplete server.
  Server := ClassPath + '\InprocServer32';
  Result := RegWriteStringValue(HKCU, ClassPath, '', 'WindShare Explorer Command') and
    RegWriteStringValue(HKCU, Server, 'ThreadingModel', 'Apartment') and
    RegWriteStringValue(HKCU, Server, '', Dir + '\windshare_shell.dll') and
    RegWriteStringValue(HKCU, VerbPath, 'MultiSelectModel', 'Player') and
    RegWriteStringValue(HKCU, VerbPath, 'ExplorerCommandHandler', CommandId);
end;

function RunPackageCommand(const Params: String): Boolean;
var
  Code: Integer;
begin
  Result := Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    '-NoProfile -NonInteractive ' + Params, '', SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  if not Result then
    Log('event=desktop_package_failed code=' + IntToStr(Code));
end;

function RemoveSparse: Boolean;
begin
  Result := not HasInstalledSparsePackage(IdentityName) or RunPackageCommand(
    '-Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''' + IdentityName +
    ''' | Remove-AppxPackage"');
end;

function RegisterSparse(const Dir: String): Boolean;
begin
  Result := RunPackageCommand('-ExecutionPolicy Bypass -File "' + Dir +
    '\register-identity.ps1" -InstallDir "' + Dir + '"');
end;

function ApplyIntegration(const Name: String): Boolean;
var
  Mode: String;
begin
  Mode := GenerationMode(Name);
  Log('event=desktop_integration generation=' + Name + ' mode=' + Mode);
  if Mode = 'classic' then
    Result := RegisterClassic(Payload(Name)) and RemoveSparse
  else if Mode = 'none' then
    Result := RemoveSparse and RemoveClassic
  else
    Result := RegisterSparse(Payload(Name)) and RemoveClassic;
end;

function PendingFile: String;
begin
  Result := ExpandConstant('{app}\windshare-pending');
end;

function RestoreIntegration: Boolean;
begin
  // The selector, not the interrupted installer's intent, determines ownership.
  Result := ApplyIntegration(Previous);
  if not InstallLauncher(Previous) then
    Result := False;
  Log('event=desktop_integration_recovery generation=' + Previous + ' success=' + IntToStr(Ord(Result)));
  if Result then
    DeleteFile(PendingFile);
end;

function UnregisterSparsePackageForUninstall: Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while not RemoveSparse do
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

#ifndef SparsePackage
procedure ShowClassicWin11ContextMenuHint;
var
  Caption, ClickFinish: String;
  Delta: Integer;
begin
  if WizardSilent() or (not IsWindows11OrNewer) or (GenerationMode(Candidate) <> 'classic') then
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

#endif
