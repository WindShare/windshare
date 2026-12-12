const
  MOVE_REPLACE = 1;
  MOVE_WRITE_THROUGH = 8;

type
  TIntegrationAction = (iaUnavailable, iaRegister, iaRemove);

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

function MoveFileExW(FromPath, ToPath: String; Flags: DWORD): BOOL;
  external 'MoveFileExW@kernel32.dll stdcall';

function GetCurrentProcessId: DWORD;
  external 'GetCurrentProcessId@kernel32.dll stdcall';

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
  InstalledVersion := 'none';
  IntegrationAction := iaUnavailable;
  Trace('started', 'package=' + PackageVersion);
end;

function OperationContext: String;
begin
  Result := 'installed=' + InstalledVersion;
  if OperationAction <> 'uninstall' then
    Result := Result + ' requested=' + PackageVersion + ' mode=' + RequestedMode;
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
      if MoveFileExW(Temp, Dest, MOVE_REPLACE) then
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
