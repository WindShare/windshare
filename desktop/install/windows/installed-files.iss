const
  ERROR_FILE_NOT_FOUND_CODE = 2;
  ERROR_PATH_NOT_FOUND_CODE = 3;
  ERROR_ACCESS_DENIED_CODE = 5;
  ERROR_LOCK_VIOLATION_CODE = 33;
  ERROR_USER_MAPPED_FILE_CODE = 1224;
  REPARSE_POINT = $400;
  INVALID_ATTRIBUTES = $FFFFFFFF;
  GENERIC_WRITE_ACCESS = $40000000;
  DELETE_ACCESS = $00010000;
  FILE_SHARE_READ_FLAG = $00000001;
  FILE_SHARE_WRITE_FLAG = $00000002;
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

function DeleteFileW(Path: String): BOOL;
  external 'DeleteFileW@kernel32.dll stdcall';

function GetFileAttributesW(Path: String): DWORD;
  external 'GetFileAttributesW@kernel32.dll stdcall';

function PlainDirectory(const Path: String): Boolean;
var
  Attr: DWORD;
begin
  Attr := GetFileAttributesW(Path);
  Result := (Attr <> INVALID_ATTRIBUTES) and ((Attr and REPARSE_POINT) = 0) and DirExists(Path);
end;

function MissingPath(Code: DWORD): Boolean;
begin
  Result := (Code = ERROR_FILE_NOT_FOUND_CODE) or (Code = ERROR_PATH_NOT_FOUND_CODE);
end;

function DeletionFailure(Code: DWORD): String;
var
  Reason: String;
begin
  case Code of
    ERROR_SHARING_VIOLATION_CODE, ERROR_LOCK_VIOLATION_CODE,
      ERROR_USER_MAPPED_FILE_CODE: Reason := 'locked';
    ERROR_ACCESS_DENIED_CODE: Reason := 'access_denied';
  else
    Reason := 'delete_failed';
  end;
  Result := Reason + ' win32=' + IntToStr(Code);
end;

// A directory or a link replacing an installed file does not belong to Setup.
function ReplacedFile(Attr: DWORD): Boolean;
begin
  Result := (Attr <> INVALID_ATTRIBUTES) and ((Attr and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) <> 0);
end;

function TryDeleteInstalledFile(const Path: String; var Code: DWORD): Boolean;
begin
  Result := True;
  if ReplacedFile(GetFileAttributesW(Path)) then
  begin
    Trace('file_preserved', 'file=' + ExtractFileName(Path) + ' reason=unexpected_type');
    Exit;
  end;
  if DeleteFileW(Path) then
    Exit;
  // Capture the error before any other Windows call. Absence is success on a retry.
  Code := DLLGetLastError;
  Result := MissingPath(Code);
end;

function DeleteInstalledFile(const Path: String; var Failure: String): Boolean;
var
  Code: DWORD;
begin
  Result := TryDeleteInstalledFile(Path, Code);
  if not Result then
    Failure := DeletionFailure(Code);
end;

function CanDeleteInstalledFile(const Path: String; var Failure: String): Boolean;
var
  Attr, Code: DWORD;
  Handle: LongInt;
begin
  Result := True;
  // Catch locks and permissions before unregistering Explorer. Still check the
  // actual deletion because access can change during unregistration.
  Attr := GetFileAttributesW(Path);
  if ReplacedFile(Attr) then
    Exit;
  if Attr = INVALID_ATTRIBUTES then
    Code := DLLGetLastError
  else if (Attr and FILE_ATTRIBUTE_READONLY) <> 0 then
    Code := ERROR_ACCESS_DENIED_CODE
  else
  begin
    Handle := CreateFileW(Path, DELETE_ACCESS, FILE_SHARE_READ_FLAG or FILE_SHARE_WRITE_FLAG or
      FILE_SHARE_DELETE_FLAG, 0, OPEN_EXISTING_DISPOSITION, FILE_ATTRIBUTE_NORMAL_FLAG, 0);
    if Handle <> INVALID_HANDLE then
    begin
      CloseHandle(Handle);
      Exit;
    end;
    Code := DLLGetLastError;
  end;
  Result := MissingPath(Code);
  if not Result then
    Failure := DeletionFailure(Code);
end;

procedure RecordRemovalFailed(const Path, Failure: String);
begin
  ReportFailure('remove_state', Failure + ' file=' + ExtractFileName(Path), 'check_access_and_retry_uninstall');
  SuppressibleMsgBox(CustomMessage('CannotRemoveState'), mbError, MB_OK, IDOK);
  Abort;
end;

function HasSharingViolation(const FilePath: String): Boolean;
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
    Result := DLLGetLastError = ERROR_SHARING_VIOLATION_CODE
  else
    CloseHandle(Handle);
end;

function IsFileInUse(const FilePath: String): Boolean;
begin
  Result := HasSharingViolation(FilePath);
  if Result then
    Trace('files_busy', 'file=' + ExtractFileName(FilePath) + ' reason=sharing_violation');
end;

function HasBusyRuntimeFiles(const AppDir: String): Boolean;
begin
  Result := IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_desktop.dll') or
    IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll');
end;

function WaitForRuntimeFiles(const AppDir, Prompt: String; const Silent: Boolean): Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while HasBusyRuntimeFiles(AppDir) do
  begin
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
