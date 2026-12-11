function escapePascalString(value, label, assertInnoSafe) {
  return assertInnoSafe(value, label).replaceAll("'", "''");
}

function renderRegistrationHelpers({ isSparseMsix, packageName, clsid, verbKey, assertInnoSafe }) {
  const escapedPackageName = escapePascalString(packageName, 'packageName', assertInnoSafe);
  const escapedClsid = escapePascalString(clsid, 'clsid', assertInnoSafe);
  const escapedVerbKey = escapePascalString(verbKey, 'verbKey', assertInnoSafe);

  if (isSparseMsix) {
    return `
var
  RegistrationFailed: Boolean;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  WinVer: TWindowsVersion;
begin
  Result := '';
  if not WizardIsTaskSelected('contextmenu') then
    Exit;
  GetWindowsVersionEx(WinVer);
  if (WinVer.Major < 10) or ((WinVer.Major = 10) and (WinVer.Build < 22000)) then
  begin
    Result := 'Windows Sparse Package shell integration requires Windows 11 (build 22000 or newer). ' +
      'Uncheck File Explorer integration or use the classic Windows installer.';
  end;
end;

function RunRegisterIdentity(const ExtraArgs, ActionLabel: String; var ErrorMessage: String): Boolean;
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
    ErrorMessage := ActionLabel + ' failed with exit code ' + IntToStr(ResultCode) +
      '. Sparse Package registration requires Windows 11 (build 22000+) and a trusted certificate (or Developer Mode for development builds).';
    Exit;
  end;
  Result := True;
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

  return `
procedure RemoveClassicContextMenu;
begin
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\CLSID\\{${escapedClsid}}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\AllFilesystemObjects\\shell\\${escapedVerbKey}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\*\\shell\\${escapedVerbKey}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\Directory\\shell\\${escapedVerbKey}');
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

procedure RemoveStaleSparsePackageIfPresent;
var
  PowerShell, Params: String;
  ResultCode: Integer;
begin
  if not HasInstalledSparsePackage('${escapedPackageName}') then
    Exit;
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -NonInteractive -Command "Get-AppxPackage -Name ''${escapedPackageName}'' -ErrorAction SilentlyContinue | Remove-AppxPackage"';
  if not Exec(PowerShell, Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
    Log('Warning: could not launch Windows PowerShell to remove stale Sparse Package ${escapedPackageName}.')
  else if ResultCode <> 0 then
    Log('Warning: removing stale Sparse Package ${escapedPackageName} exited with code ' + IntToStr(ResultCode) + '.');
end;
`;
}

function renderPathHelpers({ innoAppId, assertInnoSafe }) {
  const escapedInnoAppId = escapePascalString(innoAppId, 'innoAppId', assertInnoSafe);
  return `
const
  USER_ENV_SUBKEY = 'Environment';
  USER_PATH_VALUE_NAME = 'Path';
  UNINSTALL_REG_SUBKEY = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{${escapedInnoAppId}}_is1';
  MANAGED_PATH_VALUE_NAME = 'WindShareManagedPathDir';

var
  ManagedUserPathDir: String;

function ExpandEnvironmentStringsW(lpSrc: String; lpDst: String; nSize: DWORD): DWORD;
  external 'ExpandEnvironmentStringsW@kernel32.dll stdcall';

function ExpandEnvPath(const Value: String): String;
var
  Buffer: String;
  Needed: DWORD;
begin
  Result := Value;
  if Pos('%', Value) = 0 then
    Exit;
  SetLength(Buffer, 4096);
  Needed := ExpandEnvironmentStringsW(Value, Buffer, Length(Buffer));
  if (Needed > 1) and (Needed <= Length(Buffer)) then
    Result := Copy(Buffer, 1, Needed - 1);
end;

function NormalizePathEntry(const Value: String): String;
var
  S: String;
begin
  S := Trim(Value);
  if (Length(S) >= 2) and (S[1] = '"') and (S[Length(S)] = '"') then
    S := Copy(S, 2, Length(S) - 2);
  S := Trim(ExpandEnvPath(S));
  while (Length(S) > 3) and (S[Length(S)] = '\\') do
    Delete(S, Length(S), 1);
  Result := Lowercase(S);
end;

function LoadManagedUserPathDir: String;
var
  Recorded: String;
begin
  Result := '';
  if RegQueryStringValue(HKEY_CURRENT_USER, UNINSTALL_REG_SUBKEY, MANAGED_PATH_VALUE_NAME, Recorded) then
    Result := Trim(Recorded);
end;

procedure SaveManagedUserPathDir(const Dir: String);
begin
  if Trim(Dir) = '' then
    RegDeleteValue(HKEY_CURRENT_USER, UNINSTALL_REG_SUBKEY, MANAGED_PATH_VALUE_NAME)
  else if not RegWriteStringValue(HKEY_CURRENT_USER, UNINSTALL_REG_SUBKEY, MANAGED_PATH_VALUE_NAME, Dir) then
    Log('Warning: could not record installer-managed user PATH entry ' + Dir + '.');
end;

function UserPathContainsDir(const Dir: String): Boolean;
var
  CurrentPath, Remaining, Entry, NormalizedTarget: String;
  SepPos: Integer;
begin
  Result := False;
  NormalizedTarget := NormalizePathEntry(Dir);
  if NormalizedTarget = '' then
    Exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, CurrentPath) then
    Exit;
  Remaining := CurrentPath;
  while Remaining <> '' do
  begin
    SepPos := Pos(';', Remaining);
    if SepPos > 0 then
    begin
      Entry := Copy(Remaining, 1, SepPos - 1);
      Delete(Remaining, 1, SepPos);
    end
    else
    begin
      Entry := Remaining;
      Remaining := '';
    end;
    if NormalizePathEntry(Entry) = NormalizedTarget then
    begin
      Result := True;
      Exit;
    end;
  end;
end;

function AddDirToUserPath(const Dir: String; var Added: Boolean): Boolean;
var
  CurrentPath, NormalizedTarget, NewPath: String;
begin
  Added := False;
  Result := True;
  NormalizedTarget := NormalizePathEntry(Dir);
  if NormalizedTarget = '' then
    Exit;
  if UserPathContainsDir(Dir) then
    Exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, CurrentPath) then
    CurrentPath := '';
  if CurrentPath = '' then
    NewPath := Dir
  else if CurrentPath[Length(CurrentPath)] = ';' then
    NewPath := CurrentPath + Dir
  else
    NewPath := CurrentPath + ';' + Dir;
  // Preserve REG_EXPAND_SZ so %USERPROFILE% and similar references in user PATH keep expanding.
  Result := RegWriteExpandStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, NewPath);
  Added := Result;
end;

function RemoveDirFromUserPath(const Dir: String): Boolean;
var
  CurrentPath, Remaining, Entry, NormalizedTarget, Rebuilt: String;
  SepPos: Integer;
  Changed: Boolean;
begin
  Result := True;
  NormalizedTarget := NormalizePathEntry(Dir);
  if NormalizedTarget = '' then
    Exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, CurrentPath) then
    Exit;
  Remaining := CurrentPath;
  Rebuilt := '';
  Changed := False;
  while Remaining <> '' do
  begin
    SepPos := Pos(';', Remaining);
    if SepPos > 0 then
    begin
      Entry := Copy(Remaining, 1, SepPos - 1);
      Delete(Remaining, 1, SepPos);
    end
    else
    begin
      Entry := Remaining;
      Remaining := '';
    end;
    if Trim(Entry) = '' then
      Continue;
    if NormalizePathEntry(Entry) = NormalizedTarget then
    begin
      Changed := True;
      Continue;
    end;
    if Rebuilt = '' then
      Rebuilt := Entry
    else
      Rebuilt := Rebuilt + ';' + Entry;
  end;
  if Changed then
    Result := RegWriteExpandStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, Rebuilt);
end;

procedure ReconcileUserPath(const AppDir: String; const AddToPath: Boolean);
var
  NormalizedAppDir, NormalizedManagedDir: String;
  Added: Boolean;
begin
  NormalizedAppDir := NormalizePathEntry(AppDir);
  NormalizedManagedDir := NormalizePathEntry(ManagedUserPathDir);

  if not AddToPath then
  begin
    if ManagedUserPathDir <> '' then
    begin
      if RemoveDirFromUserPath(ManagedUserPathDir) then
      begin
        Log('Removed installer-managed user PATH entry: ' + ManagedUserPathDir);
        ManagedUserPathDir := '';
      end
      else
        Log('Warning: could not remove installer-managed user PATH entry: ' + ManagedUserPathDir);
    end
    else
      Log('Skipping user PATH removal because no installer-managed entry is recorded.');
    SaveManagedUserPathDir(ManagedUserPathDir);
    Exit;
  end;

  if (ManagedUserPathDir <> '') and (NormalizedManagedDir <> NormalizedAppDir) then
  begin
    if not RemoveDirFromUserPath(ManagedUserPathDir) then
    begin
      Log('Warning: could not remove previous installer-managed user PATH entry: ' + ManagedUserPathDir);
      SaveManagedUserPathDir(ManagedUserPathDir);
      Exit;
    end;
    Log('Removed previous installer-managed user PATH entry after directory change: ' + ManagedUserPathDir);
    ManagedUserPathDir := '';
    NormalizedManagedDir := '';
  end;

  if not AddDirToUserPath(AppDir, Added) then
  begin
    Log('Warning: could not add ' + AppDir + ' to user PATH.');
    SaveManagedUserPathDir(ManagedUserPathDir);
    Exit;
  end;

  if Added then
  begin
    ManagedUserPathDir := AppDir;
    Log('Added installer-managed user PATH entry: ' + AppDir);
  end
  else if (ManagedUserPathDir <> '') and (NormalizedManagedDir = NormalizedAppDir) then
  begin
    ManagedUserPathDir := AppDir;
    Log('Preserved existing installer-managed user PATH entry: ' + AppDir);
  end
  else
  begin
    // Leave pre-existing entries unmanaged so unchecking addtopath or uninstalling never
    // removes a PATH entry created manually or by the standalone wind CLI installer.
    Log('User PATH already contains ' + AppDir + '; leaving existing entry unmanaged.');
  end;

  SaveManagedUserPathDir(ManagedUserPathDir);
end;

procedure RemoveManagedUserPath;
begin
  if ManagedUserPathDir = '' then
  begin
    Log('No installer-managed user PATH entry recorded; leaving user PATH unchanged during uninstall.');
    Exit;
  end;
  if RemoveDirFromUserPath(ManagedUserPathDir) then
    Log('Removed installer-managed user PATH entry during uninstall: ' + ManagedUserPathDir)
  else
    Log('Warning: could not remove installer-managed user PATH entry during uninstall: ' + ManagedUserPathDir);
end;
`;
}

export function renderInnoCodeSection({
  isSparseMsix,
  isDevelopment,
  includeCli,
  innoAppId,
  packageName,
  clsid,
  verbKey,
  assertInnoSafe,
}) {
  const devFlag = isDevelopment ? ' -DevelopmentRegistration' : '';
  const registrationHelpers = renderRegistrationHelpers({
    isSparseMsix,
    packageName,
    clsid,
    verbKey,
    assertInnoSafe,
  });
  const pathHelpers = includeCli
    ? renderPathHelpers({ innoAppId, assertInnoSafe })
    : '';

  const postInstallRegistration = isSparseMsix
    ? `    if WizardIsTaskSelected('contextmenu') then
    begin
      if not RunRegisterIdentity('${devFlag}', 'Windows shell registration', RegError) then
      begin
        RegistrationFailed := True;
        Log(RegError);
        SuppressibleMsgBox(RegError, mbError, MB_OK, IDOK);
      end;
    end
    else if not RunRegisterIdentity(' -Uninstall', 'Windows shell unregistration', RegError) then
      Log(RegError);
`
    : `    RemoveStaleSparsePackageIfPresent;
    if not WizardIsTaskSelected('contextmenu') then
      RemoveClassicContextMenu;
`;

  const uninstallRegistration = isSparseMsix
    ? `    if FileExists(ExpandConstant('{app}\\register-identity.ps1')) then
    begin
      if not RunRegisterIdentity(' -Uninstall', 'Windows shell unregistration', RegError) then
      begin
        Log(RegError);
        SuppressibleMsgBox(RegError, mbError, MB_OK, IDOK);
      end;
    end;
`
    : `    RemoveClassicContextMenu;
`;

  const preInstallStep = includeCli
    ? `  if CurStep = ssInstall then
    // Snapshot prior PATH ownership before Setup updates the Uninstall registry key.
    ManagedUserPathDir := LoadManagedUserPathDir
  else if CurStep = ssPostInstall then`
    : `  if CurStep = ssPostInstall then`;

  const postInstallPathUpdate = includeCli
    ? `    ReconcileUserPath(ExpandConstant('{app}'), WizardIsTaskSelected('addtopath'));
`
    : '';

  const uninstallPathSnapshot = includeCli
    ? `    // Read PATH ownership before Inno Setup deletes its Uninstall registry key.
    ManagedUserPathDir := LoadManagedUserPathDir;
`
    : '';

  const postUninstallStep = includeCli
    ? `  else if CurUninstallStep = usPostUninstall then
  begin
    RemoveManagedUserPath;
  end;
`
    : '';

  const runningFilesCheck = includeCli
    ? `  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll') or
    IsFileInUse(AddBackslash(AppDir) + 'wind.exe');`
    : `  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll');`;

  const runningFilesPrompt = includeCli
    ? 'WindShare (or the bundled wind CLI) is currently running. Close it before uninstalling so active shares can finish cleanly.'
    : 'WindShare is currently running. Close WindShare before uninstalling so active shares can finish cleanly.';

  const stepVars = isSparseMsix
    ? `var
  RegError: String;
`
    : '';

  return `[Code]
const
  GENERIC_WRITE_ACCESS = $40000000;
  FILE_SHARE_READ_FLAG = $00000001;
  FILE_SHARE_DELETE_FLAG = $00000004;
  OPEN_EXISTING_DISPOSITION = 3;
  FILE_ATTRIBUTE_NORMAL_FLAG = $80;
  ERROR_SHARING_VIOLATION_CODE = 32;
  INVALID_HANDLE = -1;

function CreateFileW(
  lpFileName: String;
  dwDesiredAccess: DWORD;
  dwShareMode: DWORD;
  lpSecurityAttributes: LongInt;
  dwCreationDisposition: DWORD;
  dwFlagsAndAttributes: DWORD;
  hTemplateFile: LongInt
): LongInt;
  external 'CreateFileW@kernel32.dll stdcall';

function CloseHandle(hObject: LongInt): BOOL;
  external 'CloseHandle@kernel32.dll stdcall';

function IsFileInUse(const FilePath: String): Boolean;
var
  Handle: LongInt;
begin
  Result := False;
  if not FileExists(FilePath) then
    Exit;
  // Share read/delete so transient AV or Explorer icon reads do not false-positive;
  // Windows still rejects GENERIC_WRITE on mapped executing images with ERROR_SHARING_VIOLATION.
  Handle := CreateFileW(
    FilePath,
    GENERIC_WRITE_ACCESS,
    FILE_SHARE_READ_FLAG or FILE_SHARE_DELETE_FLAG,
    0,
    OPEN_EXISTING_DISPOSITION,
    FILE_ATTRIBUTE_NORMAL_FLAG,
    0
  );
  if Handle = INVALID_HANDLE then
    Result := (DLLGetLastError = ERROR_SHARING_VIOLATION_CODE)
  else
    CloseHandle(Handle);
end;

function HasRunningAppFiles(const AppDir: String): Boolean;
begin
${runningFilesCheck}
end;
${pathHelpers}
function SameVolume(const PathA, PathB: String): Boolean;
begin
  Result := (ExtractFileDrive(PathA) <> '') and
    (CompareText(ExtractFileDrive(PathA), ExtractFileDrive(PathB)) = 0);
end;

function MoveAsideFile(const TargetPath, DestBase: String): Boolean;
var
  Attempt: Integer;
  Candidate: String;
begin
  Result := True;
  if not FileExists(TargetPath) then
    Exit;
  if DeleteFile(TargetPath) then
    Exit;
  for Attempt := 0 to 99 do
  begin
    Candidate := DestBase + '.' + GetDateTimeString('yyyymmddhhnnss', #0, #0) + '.' + IntToStr(Attempt) + '.old';
    if not FileExists(Candidate) then
    begin
      Result := RenameFile(TargetPath, Candidate);
      Exit;
    end;
  end;
  Result := False;
end;

procedure DeleteUnlockedMatches(const Dir, Pattern: String);
var
  FindRec: TFindRec;
begin
  if not DirExists(Dir) then
    Exit;
  if FindFirst(AddBackslash(Dir) + Pattern, FindRec) then
  begin
    try
      repeat
        DeleteFile(AddBackslash(Dir) + FindRec.Name);
      until not FindNext(FindRec);
    finally
      FindClose(FindRec);
    end;
  end;
end;

procedure EvacuateFileForUninstall(const TargetPath, AppDir: String);
var
  LocalTempDir, ParentDir: String;
begin
  if not FileExists(TargetPath) then
    Exit;
  if DeleteFile(TargetPath) then
    Exit;
  LocalTempDir := ExpandConstant('{localappdata}\\Temp');
  if SameVolume(AppDir, LocalTempDir) and DirExists(LocalTempDir) then
  begin
    if MoveAsideFile(TargetPath, AddBackslash(LocalTempDir) + 'windshare-shell-stale') then
      Exit;
  end;
  // RenameFile cannot cross volumes; when installed on another drive (e.g. D:\\Apps\\WindShare),
  // evacuate into the same-volume parent directory so {app} can still be deleted cleanly.
  ParentDir := ExtractFileDir(RemoveBackslashUnlessRoot(AppDir));
  if (ParentDir <> '') and (CompareText(ParentDir, RemoveBackslashUnlessRoot(AppDir)) <> 0) and DirExists(ParentDir) then
  begin
    if MoveAsideFile(TargetPath, AddBackslash(ParentDir) + 'windshare-shell-stale') then
      Exit;
  end;
  Log('Warning: could not evacuate locked file ' + TargetPath + ' during uninstall.');
end;

procedure SweepEvacuatedStaleDlls(const AppDir: String);
var
  LocalTempDir, ParentDir: String;
begin
  LocalTempDir := ExpandConstant('{localappdata}\\Temp');
  DeleteUnlockedMatches(LocalTempDir, 'windshare-shell-stale.*.old');
  ParentDir := ExtractFileDir(RemoveBackslashUnlessRoot(AppDir));
  if (ParentDir <> '') and (CompareText(ParentDir, RemoveBackslashUnlessRoot(AppDir)) <> 0) then
    DeleteUnlockedMatches(ParentDir, 'windshare-shell-stale.*.old');
end;

procedure SweepStaleShellDlls(const AppDir: String; const EvacuateLocked: Boolean);
var
  FindRec: TFindRec;
  FilePath: String;
begin
  SweepEvacuatedStaleDlls(AppDir);
  if FindFirst(AddBackslash(AppDir) + 'windshare_shell.dll.*.old', FindRec) then
  begin
    try
      repeat
        FilePath := AddBackslash(AppDir) + FindRec.Name;
        if not DeleteFile(FilePath) then
        begin
          if EvacuateLocked then
            EvacuateFileForUninstall(FilePath, AppDir);
        end;
      until not FindNext(FindRec);
    finally
      FindClose(FindRec);
    end;
  end;
end;

procedure MoveAsideLockedShellDll;
var
  AppDir, DllPath: String;
begin
  AppDir := ExpandConstant('{app}');
  SweepStaleShellDlls(AppDir, False);
  DllPath := AddBackslash(AppDir) + 'windshare_shell.dll';
  if not MoveAsideFile(DllPath, DllPath) then
    Log('Warning: could not rename locked shell DLL aside at ' + DllPath);
end;

procedure EvacuateLockedShellDllForUninstall;
var
  AppDir, DllPath: String;
begin
  AppDir := ExpandConstant('{app}');
  SweepStaleShellDlls(AppDir, True);
  DllPath := AddBackslash(AppDir) + 'windshare_shell.dll';
  EvacuateFileForUninstall(DllPath, AppDir);
end;
${registrationHelpers}
function InitializeUninstall(): Boolean;
var
  AppDir: String;
  Answer: Integer;
begin
  Result := True;
  AppDir := ExpandConstant('{app}');
  // Refuse to strip shortcuts, registry entries, or SuperShare state while WindShare
  // or its bundled wind CLI is still running, so active shares are never interrupted.
  while HasRunningAppFiles(AppDir) do
  begin
    if UninstallSilent() then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      '${runningFilesPrompt}',
      mbError,
      MB_RETRYCANCEL,
      IDCANCEL
    );
    if Answer <> IDRETRY then
    begin
      Result := False;
      Exit;
    end;
  end;
end;

procedure CurStepChanged(CurStep: TSetupStep);
${stepVars}begin
${preInstallStep}
  begin
${postInstallRegistration}${postInstallPathUpdate}  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
${stepVars}begin
  if CurUninstallStep = usUninstall then
  begin
${uninstallPathSnapshot}${uninstallRegistration}    EvacuateLockedShellDllForUninstall;
  end${postUninstallStep ? `\n${postUninstallStep}` : ';\n'}end;
`;
}
