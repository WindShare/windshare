const
  NoPublication = 'unpublished';
  PublicationInProgress = 'publishing';
  IntegrationValue = 'WindShareIntegratedGeneration';

type
  TPublication = (pubNever, pubSelected, pubRecorded, pubUnknown);
  TPayloadHealth = (phUnselected, phIncomplete, phPresent);

var
  Existing: TDirectoryRecord;
  Publication: TPublication;
  PreviousHealth: TPayloadHealth;
  PreviousDisplayVersion, PublicationHistory, IntegratedGeneration: String;

function OwnsDestination: Boolean;
begin
  Result := Existing.Ownership in [owVerified, owRecoverable];
end;

function ApplicationFilesPresent(const Dir: String): Boolean;
begin
  Result := FileExists(Dir + '\windshare.exe') and FileExists(Dir + '\windshare_host.dll') and
    FileExists(Dir + '\windshare-launcher.exe') and FileExists(Dir + '\windshare.ico');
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

procedure InspectPublication;
var
  Selected: String;
begin
  Previous := '';
  PreviousHealth := phUnselected;
  PreviousDisplayVersion := '';
  PublicationHistory := NoPublication;
  Publication := pubNever;
  InstalledVersion := 'none';
  if Existing.Ownership = owUnregistered then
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
    if ApplicationFilesPresent(Payload(Selected)) then
      PreviousHealth := phPresent
    else
    begin
      PreviousHealth := phIncomplete;
      Trace('payload_incomplete', 'generation=' + Selected);
    end;
    Exit;
  end;
  PublicationHistory := 'unknown';
  if RegQueryStringValue(HKCU, UninstallKey, PublishedValue, PublicationHistory) then
  begin
    if ValidGeneration(PublicationHistory) then
    begin
      Publication := pubRecorded;
      InstalledVersion := GenerationVersion(PublicationHistory);
      Exit;
    end;
    if (PublicationHistory = NoPublication) and (GetFileAttributesW(ActiveFile) = INVALID_ATTRIBUTES) and
      MissingPath(DLLGetLastError) then
      Exit;
  end;
  Publication := pubUnknown;
  PublicationHistory := 'unknown';
  InstalledVersion := 'unknown';
end;

function InspectInstallation: Boolean;
var
  Integrated: String;
begin
  Result := False;
  if OwnsDestination and (CompareText(Existing.Root, RemoveBackslashUnlessRoot(ExpandConstant('{app}'))) <> 0) then
    Exit;
  if (DirExists(Versions) and not PlainDirectory(Versions)) then
    Exit;
  InspectPublication;
  IntegratedGeneration := '';
  // A version remembered only for downgrade protection must not authorize
  // execution of registration code when the live selector is missing.
  if (Publication = pubSelected) and RegQueryStringValue(HKCU, UninstallKey, IntegrationValue, Integrated) and
    ValidGeneration(Integrated) and (GenerationMode(Integrated) <> 'none') and
    (PayloadKind(Payload(Integrated)) <> '') then
    IntegratedGeneration := Integrated;
  Trace('inspected', 'ownership=' + OwnershipName(Existing.Ownership) + ' publication=' +
    PublicationName + ' installed=' + InstalledVersion + ' integration=' + GenerationMode(IntegratedGeneration));
  Result := True;
end;

// A process exit between the selector swap and its history update must never
// leave an old "never published" exemption for a subsequently damaged install.
function RecordPublication(const Value: String): Boolean;
begin
  Result := RegWriteStringValue(HKCU, UninstallKey, PublishedValue, Value);
  if not Result then
    Trace('publication_record_failed', 'value=' + Value);
end;

function SetupRejection: String;
var
  Installed, Requested: Int64;
  Comparison: Integer;
  AllowDowngrade: Boolean;
begin
  Result := '';
  OperationAction := 'install';
  if Publication = pubNever then
    Exit;
  OperationAction := 'repair';
  AllowDowngrade := (InstallChannel <> 'release') or (ExpandConstant('{param:ALLOWDOWNGRADE|0}') = '1');
  if (Publication = pubUnknown) or not StrToVersion(InstalledVersion, Installed) then
  begin
    if not AllowDowngrade then
      Result := 'version_unknown';
    Exit;
  end;
  StrToVersion(PackageVersion, Requested);
  Comparison := ComparePackedVersion(Installed, Requested);
  if Comparison < 0 then
    OperationAction := 'upgrade'
  else if Comparison > 0 then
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
  Result := WaitForRunningAppFiles(ExpandConstant('{app}'), Prompt, Silent);
  if not Result or not OwnsDestination then
    Exit;
  if (Publication = pubSelected) and (PreviousHealth = phPresent) then
  begin
    Result := WaitForRunningAppFiles(Payload(Previous), Prompt, Silent);
    Exit;
  end;
  // With a damaged selector we cannot assume which copy is serving a share.
  if not PlainDirectory(Versions) or not FindFirst(AddBackslash(Versions) + '*', Entry) then
    Exit;
  try
    repeat
      if ValidGeneration(Entry.Name) and (PayloadKind(Payload(Entry.Name)) <> '') and
        not WaitForRunningAppFiles(Payload(Entry.Name), Prompt, Silent) then
      begin
        Result := False;
        Exit;
      end;
    until not FindNext(Entry);
  finally
    FindClose(Entry);
  end;
end;
