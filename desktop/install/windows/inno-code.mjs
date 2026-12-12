import { escapePascalString, renderRegistrationHelpers } from './inno-registration-code.mjs';

const INSTALL_RUNNING_FILES_PROMPT =
  'WindShare is currently running. Close it before installing so active shares can finish cleanly.';
const UNINSTALL_RUNNING_FILES_PROMPT =
  'WindShare is currently running. Close it before uninstalling so active shares can finish cleanly.';

export function renderInnoCodeSection({
  isSparseMsix,
  useDevelopmentRegistration,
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
  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll');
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

function IsDesktopDestination(const AppDir: String): Boolean;
var
  Entry: TFindRec;
begin
  // Reserve the standalone installer's default even when it has not been installed yet.
  Result := CompareText(AppDir, ExpandConstant('{localappdata}\\Programs\\WindShare')) <> 0;
  if not Result then
    Exit;

  // Only this channel's previous setup can vouch for a non-empty destination.
  // Checking at install time also covers unattended /DIR overrides.
  if (not DirExists(AppDir)) or (CompareText(AppDir, GetPreviousData('DesktopDir', '')) = 0) then
    Exit;
  Result := False;
  if FindFirst(AddBackslash(AppDir) + '*', Entry) then
  begin
    try
      repeat
        if (Entry.Name <> '.') and (Entry.Name <> '..') then
          Exit;
      until not FindNext(Entry);
      Result := True;
    finally
      FindClose(Entry);
    end;
  end;
end;

procedure RegisterPreviousData(PreviousDataKey: Integer);
begin
  SetPreviousData(PreviousDataKey, 'DesktopDir', ExpandConstant('{app}'));
end;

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
${sparseInstallPrerequisiteCheck}  if not IsDesktopDestination(ExpandConstant('{app}')) then
  begin
    Log('event=desktop_install_rejected reason=directory_not_dedicated dir=' + ExpandConstant('{app}'));
    Result := 'Choose an empty folder dedicated to WindShare Desktop.';
    Exit;
  end;
  if not WaitForRunningAppFiles(ExpandConstant('{app}'), '${INSTALL_RUNNING_FILES_PROMPT}', WizardSilent()) then
    Result := '${INSTALL_RUNNING_FILES_PROMPT}';
end;

function InitializeUninstall(): Boolean;
begin
  Result := WaitForRunningAppFiles(ExpandConstant('{app}'), '${UNINSTALL_RUNNING_FILES_PROMPT}', UninstallSilent());
end;

procedure CurStepChanged(CurStep: TSetupStep);
${postInstallStepVars}begin
  if CurStep = ssPostInstall then
  begin
${postInstallRegistration}
  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
  begin
${uninstallRegistration}    EvacuateLockedShellDllForUninstall;
  end;
end;
`;
}
