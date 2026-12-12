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
  begin
    Result := DLLGetLastError = ERROR_SHARING_VIOLATION_CODE;
    if Result then
      Trace('files_busy', 'file=' + ExtractFileName(FilePath) + ' reason=sharing_violation');
  end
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
