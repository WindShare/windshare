type
  TInstallation = (isNew, isPublished, isDamaged);

var
  Installation: TInstallation;
  PreviousDisplayVersion: String;

function InspectInstallation(Removing: Boolean): Boolean;
var
  Root, Registered: String;
  Packed: Int64;
begin
  Result := False;
  Previous := '';
  PreviousDisplayVersion := '';
  InstalledVersion := 'none';
  Root := RemoveBackslashUnlessRoot(ExpandConstant('{app}'));
  Registered := InstalledDirectory;
  if (DirExists(Root) and not PlainDirectory(Root)) or
    (DirExists(Versions) and not PlainDirectory(Versions)) then
    Exit;
  if Registered = '' then
  begin
    Installation := isNew;
    Result := not Removing and IsAvailableDirectory(Root);
    Exit;
  end;
  if CompareText(Registered, Root) <> 0 then
    Exit;
  RegQueryStringValue(HKCU, UninstallKey, 'DisplayVersion', PreviousDisplayVersion);
  if ReadActive(Previous) and (PayloadKind(Payload(Previous)) <> '') then
  begin
    Installation := isPublished;
    InstalledVersion := GenerationVersion(Previous);
    Trace('active', 'generation=' + Previous + ' mode=' + GenerationMode(Previous));
  end
  else
  begin
    // The registry and channel receipt still identify this root. DisplayVersion
    // can enforce downgrade policy, but never selects code to run or restore.
    Installation := isDamaged;
    Previous := '';
    InstalledVersion := 'unknown';
    // Inno accepts empty and partial versions as zero. Only a complete release
    // tag or a four-part package version can establish a downgrade boundary.
    if StrToVersion(PreviousDisplayVersion, Packed) and
      ((PreviousDisplayVersion = VersionToStr(Packed)) or (PreviousDisplayVersion + '.0' = VersionToStr(Packed))) then
      InstalledVersion := VersionToStr(Packed);
    if FileExists(ActiveFile) then
      Trace('selector_unavailable', 'reason=invalid installed=' + InstalledVersion)
    else
      Trace('selector_unavailable', 'reason=missing installed=' + InstalledVersion);
  end;
  Result := True;
end;

function SetupRejection: String;
var
  Installed, Requested: Int64;
  Comparison: Integer;
  AllowDowngrade: Boolean;
begin
  Result := '';
  OperationAction := 'install';
  if Installation = isNew then
    Exit;
  OperationAction := 'repair';
  AllowDowngrade := (InstallChannel <> 'release') or (ExpandConstant('{param:ALLOWDOWNGRADE|0}') = '1');
  if not StrToVersion(InstalledVersion, Installed) then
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
  if not Result or (Installation = isNew) then
    Exit;
  if Installation = isPublished then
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
