type
  TInstallationAttempt = record
    Root, Name, Versions, Payload, Pending, Marker: String;
    Origin: TAttemptOrigin;
    Snapshot: TSetupRecord;
  end;

function ReadAttempt(const Root: String; Origin: TAttemptOrigin; var Attempt: TInstallationAttempt): Boolean;
var
  Saved: String;
begin
  Result := False;
  if not DedicatedLocation(Root) or not PlainDirectory(Root) then
    Exit;
  Attempt.Origin := Origin;
  if Origin = aoRebuild then
  begin
    if ReadRebuild(Root, Attempt.Name, Attempt.Snapshot) <> rcMatch then
      Exit;
  end
  else
  begin
    if not RegQueryStringValue(HKCU, AttemptKey, AttemptValue, Saved) or (Pos('|', Saved) < 2) then
      Exit;
    Attempt.Name := Copy(Saved, 1, Pos('|', Saved) - 1);
    if not ValidGeneration(Attempt.Name) or
      (CompareText(Saved, AttemptIdentity(Root, Attempt.Name)) <> 0) then
      Exit;
    Attempt.Snapshot := SetupRecord(NoPublication, '');
  end;
  // Reconstruct paths from the checked destination and validated generation.
  // Never use a path parsed from an attempt receipt for cleanup.
  Attempt.Root := Root;
  Attempt.Versions := AddBackslash(Root) + 'versions';
  // A crash can leave only the witnessed root, including during cleanup.
  if not PlainDirectory(Attempt.Versions) and ((Origin <> aoRebuild) or
    (GetFileAttributesW(Attempt.Versions) <> INVALID_ATTRIBUTES) or not MissingPath(DLLGetLastError)) then
    Exit;
  Attempt.Payload := AddBackslash(Attempt.Versions) + Attempt.Name;
  Attempt.Marker := AddBackslash(Attempt.Payload) + PayloadMarker;
  Attempt.Pending := AddBackslash(Root) + PendingName;
  Result := True;
end;

function MatchesSnapshot(const Path: String; const Attempt: TInstallationAttempt): Boolean;
var
  Data: TArrayOfString;
begin
  Result := not ReplacedFile(GetFileAttributesW(Path)) and
    LoadStringsFromFile(Path, Data) and (GetArrayLength(Data) = SnapshotSize) and
    (Data[SnapshotApp] = DesktopAppId) and (Data[SnapshotCandidate] = Attempt.Name) and
    (Data[SnapshotHistory] = Attempt.Snapshot.History) and (Data[SnapshotVersion] = Attempt.Snapshot.Version) and
    (Data[SnapshotSelected] = Attempt.Snapshot.Selected) and (Data[SnapshotDeselected] = Attempt.Snapshot.Deselected);
end;

function MatchExtractedFile(const Attempt: TInstallationAttempt; const Path: String; const Entry: TFindRec): Boolean;
var
  Receipt: String;
begin
  Result := False;
  if (Pos('is-', Entry.Name) = 1) and (ExtractFileExt(Entry.Name) = '.tmp') then
  begin
    Result := RegQueryStringValue(HKCU, AttemptKey, PartialValue, Receipt) and
      (CompareText(Receipt, PartialReceipt(Attempt.Name, Path, Entry)) = 0);
    Exit;
  end;
  if Path = Attempt.Payload + '\active.tmp' then
  begin
    Result := MatchesSnapshot(Path, Attempt);
    Exit;
  end;
  if not RegQueryStringValue(HKCU, AttemptKey, Path, Receipt) or (Receipt = '') then
    Exit;
  try
    Result := ExtractedFileReceipt(Path, Attempt.Name) = Receipt;
  except
    Result := False;
  end;
end;

function CollectAttempt(const Attempt: TInstallationAttempt; const Dir: String; Files: TStringList): Boolean;
var
  Entry: TFindRec;
  Path: String;
begin
  Result := False;
  if not PlainDirectory(Dir) or not FindFirst(AddBackslash(Dir) + '*', Entry) then
    Exit;
  try
    repeat
      if (Entry.Name = '.') or (Entry.Name = '..') then
        Continue;
      if (Entry.Attributes and REPARSE_POINT) <> 0 then
        Exit;
      Path := AddBackslash(Dir) + Entry.Name;
      if (Entry.Attributes and FILE_ATTRIBUTE_DIRECTORY) <> 0 then
      begin
        if (Dir = Attempt.Versions) and (Path <> Attempt.Payload) then
        begin
          // A permitted deferred uninstall predates this attempt. Retire it after publication.
          if (Attempt.Origin = aoFirstInstall) and ValidGeneration(Entry.Name) and OnlyRetiredPayload(Path) then
            Continue;
          Exit;
        end;
        if not ((Path = Attempt.Versions) or (Path = Attempt.Payload) or
          ((Dir = Attempt.Root) and (Entry.Name = 'THIRD_PARTY_LICENSES')) or
          ((Dir = Attempt.Payload) and ((Entry.Name = 'Assets') or (Entry.Name = 'identity')))) or
          not CollectAttempt(Attempt, Path, Files) then
          Exit;
      end
      else if (Path <> Attempt.Pending) and (Path <> Attempt.Marker) then
      begin
        if not MatchExtractedFile(Attempt, Path, Entry) then
        begin
          Trace('attempt_preserved', 'candidate=' + Attempt.Name + ' reason=unexpected_file');
          Exit;
        end;
        Files.Add(Path);
      end;
    until not FindNext(Entry);
    Result := True;
  finally
    FindClose(Entry);
  end;
end;

function PlanAttemptCleanup(const Root: String; Origin: TAttemptOrigin;
  var Attempt: TInstallationAttempt; Files: TStringList): Boolean;
begin
  Result := False;
  if not ReadAttempt(Root, Origin, Attempt) or not CollectAttempt(Attempt, Root, Files) then
    Exit;
  if GetFileAttributesW(Attempt.Pending) <> INVALID_ATTRIBUTES then
  begin
    if not MatchesSnapshot(Attempt.Pending, Attempt) or (PayloadKind(Attempt.Payload) = '') then
    begin
      Trace('attempt_preserved', 'candidate=' + Attempt.Name + ' reason=snapshot_unverified');
      Exit;
    end;
    Files.Add(Attempt.Pending);
  end
  else if not MissingPath(DLLGetLastError) then
    Exit
  else if Files.Count <> 0 then
  begin
    // An interruption inside BeginPublication can leave the staged snapshot.
    if (Files.Count <> 1) or (Files[0] <> Attempt.Payload + '\active.tmp') or
      (PayloadKind(Attempt.Payload) = '') then
      Exit;
  end;
  if GetFileAttributesW(Attempt.Marker) <> INVALID_ATTRIBUTES then
  begin
    if PayloadKind(Attempt.Payload) = '' then
      Exit;
    Files.Add(Attempt.Marker);
  end
  else if not MissingPath(DLLGetLastError) then
    Exit;
  Result := True;
end;

function CanRetryAttempt(const Root: String; Origin: TAttemptOrigin): Boolean;
var
  Attempt: TInstallationAttempt;
  Files: TStringList;
begin
  Files := TStringList.Create;
  try
    Result := PlanAttemptCleanup(Root, Origin, Attempt, Files);
  finally
    Files.Free;
  end;
end;

function CleanAttempt(const Root: String; Origin: TAttemptOrigin): Boolean;
var
  Attempt: TInstallationAttempt;
  Files: TStringList;
  Failure, Registered: String;
  I: Integer;
begin
  Result := False;
  if Origin = aoRebuild then
  begin
    if (InspectOwnership(Registered) <> owRebuilding) or (CompareText(Registered, Root) <> 0) then
      Exit;
  end
  else if InspectOwnership(Registered) <> owUnregistered then
    Exit;
  Files := TStringList.Create;
  try
    if not PlanAttemptCleanup(Root, Origin, Attempt, Files) then
      Exit;
    // Preflight all files before deleting any. Remove the two witnesses last
    // so that even a second interruption during cleanup remains retryable.
    for I := 0 to Files.Count - 1 do
      if not CanDeleteInstalledFile(Files[I], Failure) then
      begin
        Trace('attempt_preserved', 'candidate=' + Attempt.Name + ' reason=' + Failure);
        Exit;
      end;
    for I := 0 to Files.Count - 1 do
      if not DeleteInstalledFile(Files[I], Failure) then
      begin
        Trace('attempt_cleanup_failed', 'candidate=' + Attempt.Name + ' reason=' + Failure);
        Exit;
      end;
    RemoveDir(AddBackslash(Root) + 'THIRD_PARTY_LICENSES');
    RemoveDir(Attempt.Payload + '\identity');
    RemoveDir(Attempt.Payload + '\Assets');
    RemoveDir(Attempt.Payload);
    RemoveDir(Attempt.Versions);
    if Origin = aoRebuild then
      Result := RemoveDir(Root)
    else
      Result := IsAvailableDirectory(Root);
    if Result then
    begin
      // The old receipts must expire even if Setup stops before the next attempt starts.
      ForgetAttempt;
      Trace('attempt_recovered', 'candidate=' + Attempt.Name);
    end;
  finally
    Files.Free;
  end;
end;

procedure RollbackAttempt(const Root: String);
begin
  // Native rollback may already have removed everything. Otherwise keep the
  // witnesses until the same ownership checks as a restart succeed.
  if Existing.Ownership = owUnregistered then
  begin
    if not CleanAttempt(Root, aoFirstInstall) and IsAvailableDirectory(Root) then
      ForgetAttempt;
  end
  else if not CleanAttempt(Root, aoRebuild) and CanRecreateLocation(Root) then
    ForgetAttempt;
end;

function PrepareDestination(const Root: String): Boolean;
begin
  Result := True;
  if Existing.Ownership = owUnregistered then
    Result := IsAvailableDirectory(Root) or CleanAttempt(Root, aoFirstInstall)
  else if (Existing.Ownership = owRebuilding) and IsInPlaceRecovery(Root, Existing) then
    Result := CleanAttempt(Root, aoRebuild);
end;
