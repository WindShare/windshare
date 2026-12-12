const
  SelectedTasks = 'Inno Setup: Selected Tasks';
  DeselectedTasks = 'Inno Setup: Deselected Tasks';
  DisplayVersion = 'DisplayVersion';
  PendingName = 'windshare-pending';
  SnapshotApp = 0;
  SnapshotCandidate = 1;
  SnapshotHistory = 2;
  SnapshotVersion = 3;
  SnapshotSelected = 4;
  SnapshotDeselected = 5;
  SnapshotSize = SnapshotDeselected + 1;
  SnapshotOriginal = SnapshotSize;
  SnapshotReplacement = SnapshotOriginal + 1;
  PreparedSize = SnapshotReplacement + 1;

type
  TRecovery = (rrNone, rrUnchanged, rrRestored, rrRemoved, rrLauncher, rrRecord, rrShell, rrNoSelector);
  TInterruption = (ipNone, ipStaged, ipLauncherPrepared, ipAfterSwitch);
  TPendingPublication = record
    Generation, Original, Replacement: String;
  end;
  TSetupRecord = record
    History, Version, Selected, Deselected: String;
  end;

var
  BeforeInstall: TSetupRecord;
  Interruption: TInterruption;
  Pending: TPendingPublication;

function PendingFile: String;
begin
  Result := AddBackslash(ExpandConstant('{app}')) + PendingName;
end;

procedure ClearPending;
var
  Failure: String;
begin
  if not DeleteInstalledFile(PendingFile, Failure) then
    Trace('pending_retained', 'reason=' + Failure + ' recovery=retry_on_next_setup');
end;

procedure CaptureSetupRecord;
begin
  BeforeInstall.History := PublicationHistory;
  BeforeInstall.Version := PreviousDisplayVersion;
  BeforeInstall.Selected := '';
  BeforeInstall.Deselected := '';
  if Publication = pubNever then
  begin
    BeforeInstall.Version := '';
    Exit;
  end;
  RegQueryStringValue(HKCU, UninstallKey, SelectedTasks, BeforeInstall.Selected);
  RegQueryStringValue(HKCU, UninstallKey, DeselectedTasks, BeforeInstall.Deselected);
end;

// Inno persists its choices and version before ssPostInstall. Keep the previous
// values across process exits, including an exit inside the host probe.
function WritePending(const Change: TPendingPublication; var Failure: TFailureDetail): Boolean;
var
  Data: TArrayOfString;
  Temp: String;
begin
  if Change.Original = Change.Replacement then
    SetArrayLength(Data, SnapshotSize)
  else
  begin
    SetArrayLength(Data, PreparedSize);
    Data[SnapshotOriginal] := Change.Original;
    Data[SnapshotReplacement] := Change.Replacement;
  end;
  Data[SnapshotApp] := DesktopAppId;
  Data[SnapshotCandidate] := Change.Generation;
  Data[SnapshotHistory] := BeforeInstall.History;
  Data[SnapshotVersion] := BeforeInstall.Version;
  Data[SnapshotSelected] := BeforeInstall.Selected;
  Data[SnapshotDeselected] := BeforeInstall.Deselected;
  Temp := Payload(Candidate) + '\active.tmp';
  Result := False;
  if ReplacedFile(GetFileAttributesW(PendingFile)) then
    Failure := FailureAt('check_pending')
  else if not SaveStringsToFile(Temp, Data, False) then
    Failure := FailureAt('stage_pending')
  else
    Result := ReplaceStagedFile(Temp, PendingFile, 'replace_pending', Failure);
  if Result then
    Pending := Change;
end;

function BeginPublication(var Failure: TFailureDetail): Boolean;
var
  Staged: TPendingPublication;
begin
  Staged.Generation := Candidate;
  Result := WritePending(Staged, Failure);
end;

function RemoveSetupValue(const Name: String): Boolean;
begin
  Result := not RegValueExists(HKCU, UninstallKey, Name) or RegDeleteValue(HKCU, UninstallKey, Name);
end;

function RestoreVersion(const Version: String): Boolean;
var
  Packed: Int64;
  Major, Minor, Revision, Build: Word;
begin
  if (Version = '') or not StrToVersion(Version, Packed) then
  begin
    Result := RemoveSetupValue(DisplayVersion) and RemoveSetupValue('MajorVersion') and
      RemoveSetupValue('MinorVersion') and RemoveSetupValue('VersionMajor') and RemoveSetupValue('VersionMinor');
    Exit;
  end;
  UnpackVersionComponents(Packed, Major, Minor, Revision, Build);
  Result := RegWriteStringValue(HKCU, UninstallKey, DisplayVersion, Version) and
    RegWriteDWordValue(HKCU, UninstallKey, 'MajorVersion', Major) and
    RegWriteDWordValue(HKCU, UninstallKey, 'VersionMajor', Major) and
    RegWriteDWordValue(HKCU, UninstallKey, 'MinorVersion', Minor) and
    RegWriteDWordValue(HKCU, UninstallKey, 'VersionMinor', Minor);
end;

function RestoreSetupRecord(const Saved: TSetupRecord): Boolean;
var
  ChoicesOK, VersionOK: Boolean;
begin
  if Saved.History = NoPublication then
  begin
    // Keep the cleanup entry accessible without advertising a runnable app.
    ChoicesOK := RemoveSetupValue(SelectedTasks) and RemoveSetupValue(DeselectedTasks);
    VersionOK := RestoreVersion('') and RemoveSetupValue('DisplayIcon') and
      RegWriteStringValue(HKCU, UninstallKey, 'DisplayName', CustomMessage('IncompleteInstall'));
  end
  else
  begin
    ChoicesOK := RegWriteStringValue(HKCU, UninstallKey, SelectedTasks, Saved.Selected) and
      RegWriteStringValue(HKCU, UninstallKey, DeselectedTasks, Saved.Deselected);
    VersionOK := RestoreVersion(Saved.Version);
  end;
  Result := RecordPublication(Saved.History) and ChoicesOK and VersionOK;
  if not Result then
    Trace('record_recovery_failed', 'stage=restore');
end;

// Recover before Inno builds the task list. Explicit /TASKS and /MERGETASKS
// still take precedence over the last successfully published preferences.
function RecoverSetupRecord: Boolean;
var
  Root, Path, Active, History, VersionsDir: String;
  Data: TArrayOfString;
  Saved: TSetupRecord;
begin
  Result := True;
  if not (InspectOwnership(Root) in [owVerified, owRecoverable]) then
    Exit;
  Path := AddBackslash(Root) + PendingName;
  if ((GetFileAttributesW(Path) and REPARSE_POINT) <> 0) or
    not LoadStringsFromFile(Path, Data) or
    ((GetArrayLength(Data) <> SnapshotSize) and (GetArrayLength(Data) <> PreparedSize)) or
    (Data[SnapshotApp] <> DesktopAppId) or not ValidGeneration(Data[SnapshotCandidate]) then
    Exit;
  Pending.Generation := Data[SnapshotCandidate];
  if GetArrayLength(Data) = PreparedSize then
  begin
    Pending.Original := Data[SnapshotOriginal];
    Pending.Replacement := Data[SnapshotReplacement];
  end;
  // A completed switch wins even if setup was interrupted before it could
  // mirror the selector in the registry. A pending file cannot select code.
  if ReadActiveAt(Root, Active) then
  begin
    VersionsDir := AddBackslash(Root) + 'versions';
    if not PlainDirectory(VersionsDir) or (PayloadKind(AddBackslash(VersionsDir) + Active) = '') then
      Exit;
    if Active = Data[SnapshotCandidate] then
    begin
      Interruption := ipAfterSwitch;
      Result := RecordPublication(Active);
      if Result then
        Trace('record_recovered', 'candidate=' + Active + ' phase=published');
      Exit;
    end;
    if Active <> Data[SnapshotHistory] then
      Exit;
  end
  else
  begin
    History := '';
    RegQueryStringValue(HKCU, UninstallKey, PublishedValue, History);
    // If the switch may have completed and the selector was subsequently
    // lost, a pending intent alone cannot waive downgrade protection.
    if Data[SnapshotHistory] = NoPublication then
    begin
      if ((History <> '') and (History <> NoPublication)) or
        (GetFileAttributesW(AddBackslash(Root) + 'windshare-active') <> INVALID_ATTRIBUTES) or
        not MissingPath(DLLGetLastError) then
        Exit;
    end
    else if not ValidGeneration(History) or (History <> Data[SnapshotHistory]) then
      Exit;
  end;
  if GetArrayLength(Data) = PreparedSize then
    Interruption := ipLauncherPrepared
  else
    Interruption := ipStaged;
  Saved.History := Data[SnapshotHistory];
  Saved.Version := Data[SnapshotVersion];
  Saved.Selected := Data[SnapshotSelected];
  Saved.Deselected := Data[SnapshotDeselected];
  Result := RestoreSetupRecord(Saved);
  if Result then
    Trace('record_recovered', 'candidate=' + Data[SnapshotCandidate] + ' phase=staged');
end;
