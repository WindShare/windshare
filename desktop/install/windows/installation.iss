const
  NoPublication = 'unpublished';
  PublicationInProgress = 'publishing';

type
  TPublication = (pubNever, pubSelected, pubRecorded, pubUnknown);
  TPayloadHealth = (phUnselected, phIncomplete, phPresent);

var
  Existing: TDirectoryRecord;
  Publication: TPublication;
  PreviousHealth: TPayloadHealth;
  PreviousDisplayVersion, PublicationHistory: String;

function OwnsDestination: Boolean;
begin
  Result := Existing.Ownership in [owVerified, owRecoverable];
end;

function RuntimeFilesPresent(const Dir: String): Boolean;
begin
  Result := FileExists(Dir + '\windshare.exe') and FileExists(Dir + '\windshare_host.dll') and
    FileExists(Dir + '\windshare_desktop.dll');
end;

function PublicationName: String;
begin
  case Publication of
    pubNever: Result := 'never';
    pubSelected: Result := 'selected';
    pubRecorded: Result := 'record_only';
  else
    Result := 'unknown';
  end;
end;

function NeverPublished(const Directory: TDirectoryRecord): Boolean;
var
  History: String;
begin
  // A failed first activation leaves an uninstall entry solely for cleanup.
  // A missing selector alone cannot erase a previous successful publication.
  Result := (Directory.Ownership = owUnregistered) or
    ((Directory.Root <> '') and RegQueryStringValue(HKCU, UninstallKey, PublishedValue, History) and
    (History = NoPublication) and
    (GetFileAttributesW(AddBackslash(Directory.Root) + 'windshare-active') = INVALID_ATTRIBUTES) and
    MissingPath(DLLGetLastError));
end;

procedure InspectPublication;
var
  Selected: String;
begin
  UnverifiedSelection := '';
  RetirementProof.Generation := '';
  Previous := '';
  PreviousHealth := phUnselected;
  PreviousDisplayVersion := '';
  PublicationHistory := NoPublication;
  Publication := pubNever;
  InstalledVersion := 'none';
  if NeverPublished(Existing) then
    Exit;
  RegQueryStringValue(HKCU, UninstallKey, 'DisplayVersion', PreviousDisplayVersion);
  // Only the live selector can authorize launching or rolling back to code.
  // Inno writes DisplayVersion before verification, so it is presentation only.
  if OwnsDestination and ReadActiveAt(Existing.Root, Selected) and (PayloadKind(Payload(Selected)) <> '') then
  begin
    Publication := pubSelected;
    Previous := Selected;
    PublicationHistory := Selected;
    InstalledVersion := GenerationVersion(Selected);
    if RuntimeFilesPresent(Payload(Selected)) then
      PreviousHealth := phPresent
    else
    begin
      PreviousHealth := phIncomplete;
      Trace('payload_incomplete', 'generation=' + Selected);
    end;
    Exit;
  end;
  UnverifiedSelection := Selected;
  PublicationHistory := 'unknown';
  if RegQueryStringValue(HKCU, UninstallKey, PublishedValue, PublicationHistory) then
  begin
    if ValidGeneration(PublicationHistory) then
    begin
      // Inno replaces the uninstall key before activation. Keep evidence for
      // cleanup separate from the selector used for launch and rollback.
      if (Existing.Ownership = owVerified) and (Selected = PublicationHistory) then
        CaptureRetirementProof(Selected);
      Publication := pubRecorded;
      InstalledVersion := GenerationVersion(PublicationHistory);
      Exit;
    end;
  end;
  Publication := pubUnknown;
  PublicationHistory := 'unknown';
  InstalledVersion := 'unknown';
end;

function InspectInstallation: Boolean;
begin
  Result := False;
  if OwnsDestination and (CompareText(Existing.Root, RemoveBackslashUnlessRoot(ExpandConstant('{app}'))) <> 0) then
    Exit;
  if (DirExists(Versions) and not PlainDirectory(Versions)) then
    Exit;
  InspectPublication;
  Trace('inspected', 'ownership=' + OwnershipName(Existing.Ownership) + ' publication=' +
    PublicationName + ' installed=' + InstalledVersion);
  Result := True;
end;

function RecordPublication(const Value: String): Boolean;
begin
  Result := RegWriteStringValue(HKCU, UninstallKey, PublishedValue, Value);
  if not Result then
    Trace('publication_record_failed', 'value=' + Value);
end;

function PlanSetup: String;
var
  Installed, Requested: Int64;
  Comparison: Integer;
  AllowDowngrade: Boolean;
begin
  Result := '';
  if Publication = pubNever then
  begin
    OperationAction := 'install';
    Exit;
  end;
  AllowDowngrade := (InstallChannel <> 'release') or (ExpandConstant('{param:ALLOWDOWNGRADE|0}') = '1');
  if (Publication = pubUnknown) or not StrToVersion(InstalledVersion, Installed) then
  begin
    if not AllowDowngrade then
      Result := 'version_unknown';
    Exit;
  end;
  StrToVersion(PackageVersion, Requested);
  Comparison := ComparePackedVersion(Installed, Requested);
  if Comparison = 0 then
    OperationAction := 'repair'
  else if Comparison < 0 then
    OperationAction := 'upgrade'
  else
  begin
    OperationAction := 'downgrade';
    if not AllowDowngrade then
      Result := 'downgrade';
  end;
end;

function WaitForInstallation(const Prompt: String; Silent: Boolean): Boolean;
var
  Entry: TFindRec;
begin
  Result := WaitForRuntimeFiles(ExpandConstant('{app}'), Prompt, Silent);
  if not Result or not OwnsDestination then
    Exit;
  if (Publication = pubSelected) and (PreviousHealth = phPresent) then
  begin
    Result := WaitForRuntimeFiles(Payload(Previous), Prompt, Silent);
    Exit;
  end;
  // With a damaged selector we cannot assume which copy is serving a share.
  if not PlainDirectory(Versions) or not FindFirst(AddBackslash(Versions) + '*', Entry) then
    Exit;
  try
    repeat
      if ValidGeneration(Entry.Name) and (PayloadKind(Payload(Entry.Name)) <> '') and
        not WaitForRuntimeFiles(Payload(Entry.Name), Prompt, Silent) then
      begin
        Result := False;
        Exit;
      end;
    until not FindNext(Entry);
  finally
    FindClose(Entry);
  end;
end;
