import { escapePascalString } from './inno-registration-code.mjs';

export function renderPathHelpers({ innoAppId, assertInnoSafe }) {
  const escapedInnoAppId = escapePascalString(innoAppId, 'innoAppId', assertInnoSafe);
  return `
const
  USER_ENV_SUBKEY = 'Environment';
  USER_PATH_VALUE_NAME = 'Path';
  ENV_BROADCAST_SECTION = 'Environment';
  ENV_BROADCAST_HWND = $FFFF;
  WM_SETTINGCHANGE_MSG = $001A;
  SMTO_ABORTIFHUNG_FLAG = $0002;
  ENV_BROADCAST_TIMEOUT_MS = 5000;
  UNINSTALL_REG_SUBKEY = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{${escapedInnoAppId}}_is1';
  MANAGED_PATH_VALUE_NAME = 'WindShareManagedPathDir';

var
  ManagedUserPathDir: String;

function ExpandEnvironmentStringsW(lpSrc: String; lpDst: String; nSize: DWORD): DWORD;
  external 'ExpandEnvironmentStringsW@kernel32.dll stdcall';

function SendMessageTimeoutW(
  hWnd: UINT_PTR;
  Msg: DWORD;
  wParam: UINT_PTR;
  lParam: String;
  fuFlags: DWORD;
  uTimeout: DWORD;
  var lpdwResult: DWORD_PTR
): INT_PTR;
  external 'SendMessageTimeoutW@user32.dll stdcall';

procedure BroadcastEnvironmentChange;
var
  MsgResult: DWORD_PTR;
begin
  MsgResult := 0;
  // Mirror Inno Setup's RefreshEnvironment (KB 104011) with SMTO_ABORTIFHUNG and a 5s cap
  // so hung top-level windows cannot wedge install or uninstall, while ensuring Explorer
  // refreshes after usPostUninstall PATH cleanup (which runs after PerformUninstall).
  if SendMessageTimeoutW(
    ENV_BROADCAST_HWND,
    WM_SETTINGCHANGE_MSG,
    0,
    ENV_BROADCAST_SECTION,
    SMTO_ABORTIFHUNG_FLAG,
    ENV_BROADCAST_TIMEOUT_MS,
    MsgResult
  ) = 0 then
    Log('Warning: WM_SETTINGCHANGE("Environment") broadcast timed out or failed (err=' + IntToStr(DLLGetLastError) + ').')
  else
    Log('Broadcast WM_SETTINGCHANGE("Environment") after user PATH update.');
end;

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

function RemoveDirFromUserPath(const Dir: String; var Removed: Boolean): Boolean;
var
  CurrentPath, Remaining, Entry, NormalizedTarget, Rebuilt: String;
  SepPos: Integer;
  Changed: Boolean;
begin
  Removed := False;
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
  begin
    Result := RegWriteExpandStringValue(HKEY_CURRENT_USER, USER_ENV_SUBKEY, USER_PATH_VALUE_NAME, Rebuilt);
    Removed := Result;
  end;
end;

procedure ReconcileUserPath(const AppDir: String; const AddToPath: Boolean);
var
  NormalizedAppDir, NormalizedManagedDir: String;
  Added, Removed, PathChanged: Boolean;
begin
  NormalizedAppDir := NormalizePathEntry(AppDir);
  NormalizedManagedDir := NormalizePathEntry(ManagedUserPathDir);
  PathChanged := False;

  if not AddToPath then
  begin
    if ManagedUserPathDir <> '' then
    begin
      if RemoveDirFromUserPath(ManagedUserPathDir, Removed) then
      begin
        if Removed then
        begin
          PathChanged := True;
          Log('Removed installer-managed user PATH entry: ' + ManagedUserPathDir);
        end
        else
          Log('Installer-managed user PATH entry already absent: ' + ManagedUserPathDir);
        ManagedUserPathDir := '';
      end
      else
        Log('Warning: could not remove installer-managed user PATH entry: ' + ManagedUserPathDir);
    end
    else
      Log('Skipping user PATH removal because no installer-managed entry is recorded.');
    SaveManagedUserPathDir(ManagedUserPathDir);
    if PathChanged then
      BroadcastEnvironmentChange;
    Exit;
  end;

  if (ManagedUserPathDir <> '') and (NormalizedManagedDir <> NormalizedAppDir) then
  begin
    if not RemoveDirFromUserPath(ManagedUserPathDir, Removed) then
    begin
      Log('Warning: could not remove previous installer-managed user PATH entry: ' + ManagedUserPathDir);
      SaveManagedUserPathDir(ManagedUserPathDir);
      Exit;
    end;
    if Removed then
    begin
      PathChanged := True;
      Log('Removed previous installer-managed user PATH entry after directory change: ' + ManagedUserPathDir);
    end
    else
      Log('Previous installer-managed user PATH entry already absent after directory change: ' + ManagedUserPathDir);
    ManagedUserPathDir := '';
    NormalizedManagedDir := '';
  end;

  if not AddDirToUserPath(AppDir, Added) then
  begin
    Log('Warning: could not add ' + AppDir + ' to user PATH.');
    SaveManagedUserPathDir(ManagedUserPathDir);
    if PathChanged then
      BroadcastEnvironmentChange;
    Exit;
  end;

  if Added then
  begin
    PathChanged := True;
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
  if PathChanged then
    BroadcastEnvironmentChange;
end;

procedure RemoveUserPathOnUninstall(const AppDir: String);
var
  NormalizedAppDir, NormalizedManagedDir: String;
  Removed, PathChanged: Boolean;
begin
  NormalizedAppDir := NormalizePathEntry(AppDir);
  NormalizedManagedDir := NormalizePathEntry(ManagedUserPathDir);
  PathChanged := False;

  if ManagedUserPathDir <> '' then
  begin
    if RemoveDirFromUserPath(ManagedUserPathDir, Removed) then
    begin
      if Removed then
      begin
        PathChanged := True;
        Log('Removed installer-managed user PATH entry during uninstall: ' + ManagedUserPathDir);
      end
      else
        Log('Installer-managed user PATH entry already absent during uninstall: ' + ManagedUserPathDir);
    end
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
      if RemoveDirFromUserPath(AppDir, Removed) then
      begin
        if Removed then
        begin
          PathChanged := True;
          Log('Removed dangling user PATH entry for removed install directory: ' + AppDir);
        end;
      end
      else
        Log('Warning: could not remove dangling user PATH entry for removed install directory: ' + AppDir);
    end
    else
      Log('No user PATH entry to clean up for removed install directory: ' + AppDir);
  end;

  if PathChanged then
    BroadcastEnvironmentChange;
end;
`;
}
