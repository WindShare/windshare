type
  TFirstInstall = record
    Root, Name, Versions, Payload, Pending, Marker: String;
  end;

function ReadFirstInstall(const Root: String; var Attempt: TFirstInstall): Boolean;
var
  Saved: String;
begin
  Result := False;
  if not DedicatedLocation(Root) or not PlainDirectory(Root) or
    not RegQueryStringValue(HKCU, AttemptKey, AttemptValue, Saved) or (Pos('|', Saved) < 2) then
    Exit;
  Attempt.Name := Copy(Saved, 1, Pos('|', Saved) - 1);
  if not ValidGeneration(Attempt.Name) or
    (CompareText(Saved, AttemptIdentity(Root, Attempt.Name)) <> 0) then
    Exit;
  // No registry-supplied path is ever passed to a filesystem operation.
  Attempt.Root := Root;
  Attempt.Versions := AddBackslash(Root) + 'versions';
  if not PlainDirectory(Attempt.Versions) then
    Exit;
  Attempt.Payload := AddBackslash(Attempt.Versions) + Attempt.Name;
  Attempt.Marker := AddBackslash(Attempt.Payload) + PayloadMarker;
  Attempt.Pending := AddBackslash(Root) + PendingName;
  Result := True;
end;

function UnpublishedAttempt(const Path, Name: String): Boolean;
var
  Data: TArrayOfString;
begin
  Result := not ReplacedFile(GetFileAttributesW(Path)) and
    LoadStringsFromFile(Path, Data) and (GetArrayLength(Data) = SnapshotSize) and
    (Data[SnapshotApp] = DesktopAppId) and (Data[SnapshotCandidate] = Name) and
    (Data[SnapshotHistory] = NoPublication) and (Data[SnapshotVersion] = '') and
    (Data[SnapshotSelected] = '') and (Data[SnapshotDeselected] = '');
end;

function MatchExtractedFile(const Attempt: TFirstInstall; const Path: String; const Entry: TFindRec): Boolean;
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
    Result := UnpublishedAttempt(Path, Attempt.Name);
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

function CollectAttempt(const Attempt: TFirstInstall; const Dir: String; Files: TStringList): Boolean;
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
          if ValidGeneration(Entry.Name) and OnlyRetiredPayload(Path) then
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

function PlanFirstInstallCleanup(const Root: String; var Attempt: TFirstInstall; Files: TStringList): Boolean;
begin
  Result := False;
  if not ReadFirstInstall(Root, Attempt) or not CollectAttempt(Attempt, Root, Files) then
    Exit;
  if GetFileAttributesW(Attempt.Pending) <> INVALID_ATTRIBUTES then
  begin
    if not UnpublishedAttempt(Attempt.Pending, Attempt.Name) or (PayloadKind(Attempt.Payload) = '') then
      Exit;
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

function CanRetryFirstInstall(const Root: String): Boolean;
var
  Attempt: TFirstInstall;
  Files: TStringList;
begin
  Files := TStringList.Create;
  try
    Result := PlanFirstInstallCleanup(Root, Attempt, Files);
  finally
    Files.Free;
  end;
end;

function PrepareFirstInstall(const Root: String): Boolean;
var
  Attempt: TFirstInstall;
  Files: TStringList;
  Failure, Registered: String;
  I: Integer;
begin
  Result := IsAvailableDirectory(Root);
  if Result or (InspectOwnership(Registered) <> owUnregistered) then
    Exit;
  Files := TStringList.Create;
  try
    if not PlanFirstInstallCleanup(Root, Attempt, Files) then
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
    Result := IsAvailableDirectory(Root);
    if Result then
      Trace('attempt_recovered', 'candidate=' + Attempt.Name);
  finally
    Files.Free;
  end;
end;
