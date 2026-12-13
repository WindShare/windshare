const
  PublishedPayload = 'WindSharePublishedPayload';

type
  TRetirementProof = record
    Generation, Kind, Digest: String;
  end;

var
  UnverifiedSelection: String;
  RetirementProof: TRetirementProof;
  GenerationsPreserved: Boolean;

// The uninstall key holds one build fingerprint, never paths or a deletion list.
// Losing this optional evidence must not invalidate an otherwise usable install.
procedure RecordPayload(const Name: String);
begin
  if not RegWriteStringValue(HKCU, UninstallKey, PublishedPayload, Name + '|' + PackageMode + '|' + PackageDigest) then
    Trace('payload_record_failed', 'generation=' + Name);
end;

procedure CaptureRetirementProof(const Name: String);
var
  Saved, Kind, Digest: String;
begin
  if RegQueryStringValue(HKCU, UninstallKey, PublishedPayload, Saved) then
  begin
    if Pos(Name + '|', Saved) <> 1 then
      Exit;
    Delete(Saved, 1, Length(Name) + 1);
    Kind := Copy(Saved, 1, Pos('|', Saved) - 1);
    Digest := Copy(Saved, Length(Kind) + 2, Length(Saved));
  end
  else
  begin
    // A same-build installer can independently establish the expected bytes.
    if RegValueExists(HKCU, UninstallKey, PublishedPayload) or (GenerationVersion(Name) <> PackageVersion) then
      Exit;
    Kind := PackageMode;
    Digest := PackageDigest;
  end;
  if not MatchesPackage(Name, Kind) or (Length(Digest) <> Length(PackageDigest)) then
    Exit;
  RetirementProof.Generation := Name;
  RetirementProof.Kind := Kind;
  RetirementProof.Digest := Digest;
end;

function VerifyUnmarkedPackage(const Dir: String): String;
var
  Files: TStringList;
  I: Integer;
  Data, Path: String;
begin
  Result := 'unexpected_contents';
  Files := TStringList.Create;
  try
    CollectPackageFiles(Dir, RetirementProof.Kind, Files);
    if RetirementProof.Kind <> 'classic' then
    begin
      Files.Add(AssetList);
      if not CollectAssets(Dir, Files) then
        Exit;
    end;
    // Reject redirected directories and unlisted files before reading any
    // executable. The digest also covers the exact MakePRI list and its PNGs.
    if not OnlyListedFiles(Dir, '', RetirementProof.Kind, Files) then
      Exit;
    Result := 'content_mismatch';
    Data := '';
    for I := 0 to Files.Count - 1 do
    begin
      Path := AddBackslash(Dir) + Files[I];
      if not FileExists(Path) or ReplacedFile(GetFileAttributesW(Path)) then
        Exit;
      Data := Data + Files[I] + ':' + Lowercase(GetSHA256OfFile(Path)) + #10;
    end;
    if Lowercase(GetSHA256OfUnicodeString(Data)) = RetirementProof.Digest then
      Result := '';
  finally
    Files.Free;
  end;
end;

function MarkerMissing(const Dir, Marker: String): Boolean;
begin
  Result := (GetFileAttributesW(AddBackslash(Dir) + Marker) = INVALID_ATTRIBUTES) and MissingPath(DLLGetLastError);
end;

function WriteRetiredMarker(const Dir, Kind: String): Boolean;
var
  Temp: String;
begin
  // Leave a cleanup-only receipt before the first deletion so locks or
  // interruption remain retryable. Never overwrite a concurrent receipt.
  Temp := ExpandConstant('{tmp}\retirement.tmp');
  Result := SaveStringToFile(Temp, DesktopAppId + ':' + Kind, False) and
    Boolean(CopyFileW(Temp, AddBackslash(Dir) + RetiredMarker, True));
end;

function RecoverRetirement(const Name, Dir: String): String;
var
  Reason: String;
begin
  Result := '';
  // Previously retired folders can contain only personal files. They have
  // no bearing on a new publication, but can prevent reuse after uninstall.
  if not IsUninstaller and (Name <> UnverifiedSelection) then
    Exit;
  Reason := 'unverified_generation';
  try
    if not PlainDirectory(Dir) then
      Reason := 'unverified_directory'
    else if not MarkerMissing(Dir, PayloadMarker) or not MarkerMissing(Dir, RetiredMarker) then
      Reason := 'unverified_receipt'
    else if RetirementProof.Generation = Name then
    begin
      Reason := VerifyUnmarkedPackage(Dir);
      if Reason = '' then
      begin
        if WriteRetiredMarker(Dir, RetirementProof.Kind) then
        begin
          Result := RetirementProof.Kind;
          Trace('retirement_recovered', 'generation=' + Name + ' kind=' + Result);
          Exit;
        end;
        Reason := 'retirement_record_failed';
      end;
    end;
  except
    Reason := 'verification_failed';
  end;
  GenerationsPreserved := True;
  Trace('generation_preserved', 'generation=' + Name + ' reason=' + Reason + ' recovery=choose_empty_folder');
end;

procedure NotifyPreservedGenerations(Silent: Boolean);
begin
  if GenerationsPreserved and not Silent then
    SuppressibleMsgBox(FmtMessage(CustomMessage('PreservedVersions'), [Versions]), mbInformation, MB_OK, IDOK);
end;
