import { escapePascalString, renderRegistrationHelpers } from './inno-registration-code.mjs';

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
    // Leave pre-existing entries unmanaged so unchecking addtopath, or uninstalling from a
    // shared directory that still contains other files, never removes a user-maintained PATH entry.
    Log('User PATH already contains ' + AppDir + '; leaving existing entry unmanaged.');
  end;

  SaveManagedUserPathDir(ManagedUserPathDir);
end;

procedure RemoveUserPathOnUninstall(const AppDir: String);
var
  NormalizedAppDir, NormalizedManagedDir: String;
begin
  NormalizedAppDir := NormalizePathEntry(AppDir);
  NormalizedManagedDir := NormalizePathEntry(ManagedUserPathDir);

  if ManagedUserPathDir <> '' then
  begin
    if RemoveDirFromUserPath(ManagedUserPathDir) then
      Log('Removed installer-managed user PATH entry during uninstall: ' + ManagedUserPathDir)
    else
      Log('Warning: could not remove installer-managed user PATH entry during uninstall: ' + ManagedUserPathDir);
  end;

  // Inno Setup only removes {app} automatically when Setup created it. If {app} already
  // existed before install (for example, a standalone wind CLI directory upgraded in place
  // by WindShare Desktop) and is now empty after uninstall, remove the empty directory and
  // prune its dangling PATH entry. RemoveDir leaves non-empty shared directories intact.
  if (NormalizedAppDir <> '') and DirExists(AppDir) then
  begin
    if RemoveDir(AppDir) then
      Log('Removed empty pre-existing install directory during uninstall: ' + AppDir);
  end;

  if (NormalizedAppDir <> '') and (NormalizedAppDir <> NormalizedManagedDir) then
  begin
    if DirExists(AppDir) then
      Log('Install directory still exists after uninstall; leaving unmanaged user PATH entry intact: ' + AppDir)
    else if UserPathContainsDir(AppDir) then
    begin
      if RemoveDirFromUserPath(AppDir) then
        Log('Removed dangling user PATH entry for removed install directory: ' + AppDir)
      else
        Log('Warning: could not remove dangling user PATH entry for removed install directory: ' + AppDir);
    end
    else
      Log('No user PATH entry to clean up for removed install directory: ' + AppDir);
  end;
end;
`;
}

export function renderInnoCodeSection({
  isSparseMsix,
  useDevelopmentRegistration,
  includeCli,
  innoAppId,
  packageName,
  clsid,
  verbKey,
  assertInnoSafe,
}) {
  const escapedPackageName = escapePascalString(packageName, 'packageName', assertInnoSafe);
  const registrationHelpers = renderRegistrationHelpers({
    isSparseMsix,
    useDevelopmentRegistration,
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
      if RegisterSparsePackage(RegError) then
        // Clear any classic COM entries only after Sparse Package registration succeeds so a
        // failed upgrade preserves the user's working classic context menu.
        RemoveClassicContextMenu
      else
      begin
        RegistrationFailed := True;
        Log(RegError);
        SuppressibleMsgBox(RegError, mbError, MB_OK, IDOK);
      end;
    end
    else
    begin
      if HasInstalledSparsePackage('${escapedPackageName}') then
      begin
        if not UnregisterSparsePackage(RegError) then
        begin
          RegistrationFailed := True;
          Log(RegError);
          SuppressibleMsgBox(RegError, mbError, MB_OK, IDOK);
        end;
      end;
      if not RegistrationFailed then
        RemoveClassicContextMenu;
    end;
`
    : `    RemoveStaleSparsePackageIfPresent;
    if not WizardIsTaskSelected('contextmenu') then
      RemoveClassicContextMenu;
`;

  const uninstallRegistration = isSparseMsix
    ? `    if not UnregisterSparsePackageForUninstall then
      Abort;
    RemoveClassicContextMenu;
`
    : `    RemoveStaleSparsePackageIfPresent;
    RemoveClassicContextMenu;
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
    RemoveUserPathOnUninstall(ExpandConstant('{app}'));
  end;
`
    : '';

  const runningFilesCheck = includeCli
    ? `  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll') or
    IsFileInUse(AddBackslash(AppDir) + 'wind.exe');`
    : `  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll');`;

  const installRunningFilesPrompt = includeCli
    ? 'WindShare (or the bundled wind CLI) is currently running. Close it before installing so active shares can finish cleanly.'
    : 'WindShare is currently running. Close WindShare before installing so active shares can finish cleanly.';

  const uninstallRunningFilesPrompt = includeCli
    ? 'WindShare (or the bundled wind CLI) is currently running. Close it before uninstalling so active shares can finish cleanly.'
    : 'WindShare is currently running. Close WindShare before uninstalling so active shares can finish cleanly.';

  const sparseInstallPrerequisiteCheck = isSparseMsix
    ? `  Result := ValidateSparsePackagePrerequisites;
  if Result <> '' then
    Exit;
`
    : `  Result := '';
`;

  const postInstallStepVars = isSparseMsix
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

function WaitForRunningAppFiles(const AppDir, Prompt: String; const Silent: Boolean): Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while HasRunningAppFiles(AppDir) do
  begin
    Log('Blocked by running WindShare files in ' + AppDir + ': ' + Prompt);
    if Silent then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      Prompt,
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

procedure AddUniqueDir(var Dirs: TArrayOfString; const Candidate: String);
var
  Normalized: String;
  I, Count: Integer;
begin
  Normalized := RemoveBackslashUnlessRoot(Trim(Candidate));
  if Normalized = '' then
    Exit;
  Count := GetArrayLength(Dirs);
  for I := 0 to Count - 1 do
  begin
    if CompareText(Dirs[I], Normalized) = 0 then
      Exit;
  end;
  SetArrayLength(Dirs, Count + 1);
  Dirs[Count] := Normalized;
end;

procedure CollectOsTempDirs(var Dirs: TArrayOfString);
begin
  SetArrayLength(Dirs, 0);
  AddUniqueDir(Dirs, ExpandConstant('{localappdata}\\Temp'));
  AddUniqueDir(Dirs, GetEnv('TEMP'));
  AddUniqueDir(Dirs, GetEnv('TMP'));
end;

function TryEvacuateToTempDir(const TargetPath, AppDir, TempDir: String): Boolean;
var
  NormalizedAppDir: String;
begin
  Result := False;
  if (TempDir = '') or (not DirExists(TempDir)) then
    Exit;
  NormalizedAppDir := RemoveBackslashUnlessRoot(Trim(AppDir));
  // Never evacuate into {app} itself or a subdirectory of {app}.
  if (CompareText(TempDir, NormalizedAppDir) = 0) or
    (Pos(Lowercase(AddBackslash(NormalizedAppDir)), Lowercase(AddBackslash(TempDir))) = 1) then
    Exit;
  if not SameVolume(AppDir, TempDir) then
    Exit;
  Result := MoveAsideFile(TargetPath, AddBackslash(TempDir) + 'windshare-shell-stale');
end;

procedure EvacuateFileForUninstall(const TargetPath, AppDir: String);
var
  TempDirs: TArrayOfString;
  I: Integer;
begin
  if not FileExists(TargetPath) then
    Exit;
  if DeleteFile(TargetPath) then
    Exit;
  // Only evacuate locked shell DLLs into OS-managed temp directories on the same volume.
  // Never fall back to AppDir's parent directory (which can be a drive root like D:\\)
  // because uninstall will not run again to clean it up; leaving a single locked DLL
  // inside {app} lets Inno Setup show its standard residual-files notice cleanly.
  CollectOsTempDirs(TempDirs);
  for I := 0 to GetArrayLength(TempDirs) - 1 do
  begin
    if TryEvacuateToTempDir(TargetPath, AppDir, TempDirs[I]) then
      Exit;
  end;
  Log('Warning: could not evacuate locked file ' + TargetPath + ' to a same-volume OS temp directory; leaving it inside ' + AppDir + '.');
end;

procedure SweepEvacuatedStaleDlls;
var
  TempDirs: TArrayOfString;
  I: Integer;
begin
  CollectOsTempDirs(TempDirs);
  for I := 0 to GetArrayLength(TempDirs) - 1 do
    DeleteUnlockedMatches(TempDirs[I], 'windshare-shell-stale.*.old');
end;

procedure SweepStaleShellDlls(const AppDir: String; const EvacuateLocked: Boolean);
var
  FindRec: TFindRec;
  FilePath: String;
begin
  SweepEvacuatedStaleDlls;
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
function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
${sparseInstallPrerequisiteCheck}  // Refuse to overwrite installed binaries while WindShare or its bundled wind CLI is
  // running so active shares are never bypassed via Restart Manager or interrupted mid-transfer.
  if not WaitForRunningAppFiles(ExpandConstant('{app}'), '${installRunningFilesPrompt}', WizardSilent()) then
    Result := '${installRunningFilesPrompt}';
end;

function InitializeUninstall(): Boolean;
begin
  // Refuse to strip shortcuts, registry entries, or SuperShare state while WindShare
  // or its bundled wind CLI is still running, so active shares are never interrupted.
  Result := WaitForRunningAppFiles(ExpandConstant('{app}'), '${uninstallRunningFilesPrompt}', UninstallSilent());
end;

procedure CurStepChanged(CurStep: TSetupStep);
${postInstallStepVars}begin
${preInstallStep}
  begin
${postInstallRegistration}${postInstallPathUpdate}  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
  begin
${uninstallPathSnapshot}${uninstallRegistration}    EvacuateLockedShellDllForUninstall;
  end${postUninstallStep ? `\n${postUninstallStep}` : ';\n'}end;
`;
}
