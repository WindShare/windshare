const
  FILE_FLAG_BACKUP_SEMANTICS = $02000000;
  FILE_FLAG_OPEN_REPARSE_POINT = $00200000;

type
  THandleFileInformation = record
    Attributes, CreatedLow, CreatedHigh, AccessLow, AccessHigh, WrittenLow, WrittenHigh: DWORD;
    Volume, SizeHigh, SizeLow, Links, IndexHigh, IndexLow: DWORD;
  end;

function GetFileInformationByHandle(Handle: LongInt; var Info: THandleFileInformation): BOOL;
  external 'GetFileInformationByHandle@kernel32.dll stdcall';

function DirectoryIdentity(const Dir: String): String;
var
  Handle: LongInt;
  Info: THandleFileInformation;
begin
  Result := '';
  Handle := CreateFileW(Dir, 0, FILE_SHARE_READ_FLAG or FILE_SHARE_WRITE_FLAG or FILE_SHARE_DELETE_FLAG,
    0, OPEN_EXISTING_DISPOSITION, FILE_FLAG_BACKUP_SEMANTICS or FILE_FLAG_OPEN_REPARSE_POINT, 0);
  if Handle = INVALID_HANDLE then
    Exit;
  try
    if Boolean(GetFileInformationByHandle(Handle, Info)) and
      ((Info.Attributes and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) = FILE_ATTRIBUTE_DIRECTORY) then
      Result := IntToStr(Info.Volume) + ':' + IntToStr(Info.IndexHigh) + ':' + IntToStr(Info.IndexLow) +
        ':' + IntToStr(Info.CreatedHigh) + ':' + IntToStr(Info.CreatedLow);
  finally
    CloseHandle(Handle);
  end;
end;

function RegistrationDigest(const Saved: TSetupRecord): String;
begin
  Result := GetSHA256OfUnicodeString(Saved.History + #10 + Saved.Version + #10 +
    Saved.Selected + #10 + Saved.Deselected);
end;

function RegisteredSnapshot: TSetupRecord;
var
  History, Version: String;
begin
  if not RegQueryStringValue(HKCU, UninstallKey, PublishedValue, History) or
    not ((History = NoPublication) or ValidGeneration(History)) then
    History := 'unknown';
  RegQueryStringValue(HKCU, UninstallKey, DisplayVersion, Version);
  Result := SetupRecord(History, Version);
end;

function ReadRebuild(const Root: String; var Name, Digest: String): Boolean;
var
  Saved, Identity, Prefix: String;
begin
  Result := False;
  if not RegQueryStringValue(HKCU, UninstallKey, RebuildValue, Saved) or (Pos('|', Saved) < 2) then
    Exit;
  Name := Copy(Saved, 1, Pos('|', Saved) - 1);
  if not ValidGeneration(Name) or not PlainDirectory(ExtractFileDir(Root)) then
    Exit;
  Identity := DirectoryIdentity(Root);
  Prefix := AttemptIdentity(Root, Name) + '|' + Identity + '|';
  if (Identity = '') or (CompareText(Copy(Saved, 1, Length(Prefix)), Prefix) <> 0) then
    Exit;
  Digest := Copy(Saved, Length(Prefix) + 1, Length(Saved));
  Result := True;
end;

function IsRebuildRoot(const Root: String): Boolean;
var
  Name, Digest: String;
begin
  Result := ReadRebuild(Root, Name, Digest);
end;

function RecreateRoot(const Root: String): Boolean;
var
  Stage, Identity, Registered, Digest: String;
begin
  Result := False;
  // Bind the empty directory before exposing it at the registered path. A
  // no-replace rename cannot adopt a folder that returned during confirmation.
  Stage := AddBackslash(ExtractFileDir(Root)) + '.windshare-' + OperationId;
  Digest := RegistrationDigest(BeforeInstall);
  if not CanRecreateLocation(Root) or (InspectOwnership(Registered) <> owMissing) or
    (CompareText(Registered, Root) <> 0) or (RegistrationDigest(RegisteredSnapshot) <> Digest) or
    not CreateDir(Stage) then
    Exit;
  try
    Identity := DirectoryIdentity(Stage);
    // Inno replaces the uninstall key when it commits extraction. The witness
    // expires with the old registration even if ssPostInstall never runs.
    if Identity = '' then
    begin
      Trace('rebuild_failed', 'candidate=' + Candidate + ' reason=identity_unavailable');
      Exit;
    end;
    if not RegWriteStringValue(HKCU, UninstallKey, RebuildValue,
      AttemptIdentity(Root, Candidate) + '|' + Identity + '|' + Digest) then
    begin
      Trace('rebuild_failed', 'candidate=' + Candidate + ' reason=attempt_write_failed');
      Exit;
    end;
    if not MoveFileExW(Stage, Root, MOVE_WRITE_THROUGH) then
    begin
      Trace('rebuild_failed', 'candidate=' + Candidate + ' reason=rename_failed win32=' + IntToStr(DLLGetLastError));
      RegDeleteValue(HKCU, UninstallKey, RebuildValue);
      Exit;
    end;
    Result := DirectoryIdentity(Root) = Identity;
    if Result then
      TrackExtraction
    else
      Trace('rebuild_failed', 'candidate=' + Candidate + ' reason=identity_changed');
  finally
    if not Result then
      RemoveDir(Stage);
  end;
end;
