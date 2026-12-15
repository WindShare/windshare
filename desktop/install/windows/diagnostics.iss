const
  MOVE_REPLACE = 1;
  MOVE_WRITE_THROUGH = 8;
  ERROR_NOT_SAME_DEVICE_CODE = 17;

type
  TIntegrationAction = (iaUnavailable, iaRegister, iaRemove);
  TCodeSource = (csNone, csWin32, csChildExit);
  TFailureDetail = record
    Step: String;
    Source: TCodeSource;
    Code: Integer;
  end;

var
  OperationId, OperationAction, InstalledVersion: String;
  IntegrationAction: TIntegrationAction;

// The generation describes what this payload can provide. Only the action
// distinguishes an explicit opt-out from an unavailable integration.
function RequestedMode: String;
begin
  if IntegrationAction = iaRegister then
    Result := PackageMode
  else
    Result := 'none';
end;

function CopyFileW(ExistingPath, NewPath: String; FailIfExists: BOOL): BOOL;
  external 'CopyFileW@kernel32.dll stdcall';

function MoveFileExW(FromPath, ToPath: String; Flags: DWORD): BOOL;
  external 'MoveFileExW@kernel32.dll stdcall';

function GetCurrentProcessId: DWORD;
  external 'GetCurrentProcessId@kernel32.dll stdcall';

// Only external calls with a documented error result can supply a code.
// Inno helpers returning Boolean do not update DLLGetLastError reliably.
function FailureAt(const Step: String): TFailureDetail;
begin
  Result.Step := Step;
  Result.Source := csNone;
end;

function Win32Failure(const Step: String; Code: Integer): TFailureDetail;
begin
  Result.Step := Step;
  Result.Source := csWin32;
  Result.Code := Code;
end;

function FailureFields(const Detail: TFailureDetail; const Prefix: String): String;
begin
  Result := '';
  if Detail.Step = '' then
    Exit;
  Result := ' ' + Prefix + 'step=' + Detail.Step;
  case Detail.Source of
    csWin32: Result := Result + ' ' + Prefix + 'win32=' + IntToStr(Detail.Code);
    csChildExit: Result := Result + ' ' + Prefix + 'child_exit=' + IntToStr(Detail.Code);
  end;
end;

function RunChecked(const Step, ProgramPath, Params, WorkingDir: String; var Failure: TFailureDetail): Boolean;
var
  Code: Integer;
begin
  // Exec returns a launch error only when no child was started.
  Result := Exec(ProgramPath, Params, WorkingDir, SW_HIDE, ewWaitUntilTerminated, Code);
  if not Result then
    Failure := Win32Failure(Step, Code)
  else if Code <> 0 then
  begin
    Failure.Step := Step;
    Failure.Source := csChildExit;
    Failure.Code := Code;
    Result := False;
  end;
end;

function EventLine(const Event, Fields: String): String;
begin
  Result := 'event=desktop_' + Event + ' operation=' + OperationId +
    ' action=' + OperationAction + ' channel=' + InstallChannel + ' ' + Fields;
end;

procedure Trace(const Event, Fields: String);
begin
  Log(EventLine(Event, Fields));
end;

procedure BeginOperation(const Action: String);
begin
  // One wizard can revisit preparation before a candidate even exists.
  OperationId := GetDateTimeString('yyyymmddhhnnsszzz', #0, #0) + '-' + IntToStr(GetCurrentProcessId);
  OperationAction := Action;
  InstalledVersion := 'unknown';
  IntegrationAction := iaUnavailable;
  Trace('started', 'package=' + PackageVersion);
end;

function OperationContext: String;
begin
  Result := 'installed=' + InstalledVersion;
  if OperationAction <> 'uninstall' then
    Result := Result + ' requested=' + PackageVersion + ' mode=' + RequestedMode;
end;

function PublishDiagnostic(const Temp, Dest: String): Boolean;
var
  Stage: String;
begin
  Result := Boolean(MoveFileExW(Temp, Dest, MOVE_REPLACE));
  if Result or (DLLGetLastError <> ERROR_NOT_SAME_DEVICE_CODE) then
    Exit;
  // TMP and TEMP can be on different volumes. Copy only to a new sibling,
  // so the public log is still replaced by rename even if it is a link.
  Stage := Dest + '.' + OperationId + '.tmp';
  if not CopyFileW(Temp, Stage, True) then
    Exit;
  Result := Boolean(MoveFileExW(Stage, Dest, MOVE_REPLACE));
  if not Result then
    DeleteFile(Stage);
end;

procedure ReportProblem(const Event, Stage, Reason, Recovery: String);
var
  Line, Temp, Dest: String;
begin
  Line := EventLine(Event, OperationContext + ' stage=' + Stage +
    ' reason=' + Reason + ' recovery=' + Recovery);
  Log(Line);
  // A normal double-click has no /LOG. Keep only the latest path-free failure
  // per channel and never truncate an existing file through a link in TEMP.
  try
    if GetEnv('TEMP') = '' then
      Exit;
    Temp := ExpandConstant('{tmp}\failure.txt');
    Dest := AddBackslash(GetEnv('TEMP')) + IdentityName + '-last-failure.log';
    if SaveStringToFile(Temp, AnsiString(Line + #13#10), False) then
      if PublishDiagnostic(Temp, Dest) then
        Exit;
  except
    // Diagnostics must never change the outcome of an install or removal.
  end;
  Trace('diagnostic_skipped', 'stage=' + Stage);
end;

procedure ReportFailure(const Stage, Reason, Recovery: String);
begin
  ReportProblem('failed', Stage, Reason, Recovery);
end;
