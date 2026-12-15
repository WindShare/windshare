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

function QueryDirectoryInfo(const Dir: String; var Info: THandleFileInformation; var Failure: TFailureDetail): Boolean;
var
  Handle: LongInt;
begin
  Result := False;
  Handle := CreateFileW(Dir, 0, FILE_SHARE_READ_FLAG or FILE_SHARE_WRITE_FLAG or FILE_SHARE_DELETE_FLAG,
    0, OPEN_EXISTING_DISPOSITION, FILE_FLAG_BACKUP_SEMANTICS or FILE_FLAG_OPEN_REPARSE_POINT, 0);
  if Handle = INVALID_HANDLE then
  begin
    Failure := Win32Failure('open_directory', DLLGetLastError);
    Exit;
  end;
  try
    Result := Boolean(GetFileInformationByHandle(Handle, Info));
    if not Result then
      Failure := Win32Failure('query_directory', DLLGetLastError);
  finally
    CloseHandle(Handle);
  end;
end;

function PlainDirectoryInfo(const Info: THandleFileInformation): Boolean;
begin
  Result := (Info.Attributes and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) = FILE_ATTRIBUTE_DIRECTORY;
end;

function DirectoryIdentity(const Info: THandleFileInformation): String;
begin
  Result := IntToStr(Info.Volume) + ':' + IntToStr(Info.IndexHigh) + ':' + IntToStr(Info.IndexLow) +
    ':' + IntToStr(Info.CreatedHigh) + ':' + IntToStr(Info.CreatedLow);
end;

function VerifyRebuildRoot(const Root, Expected: String; var Failure: TFailureDetail): TRebuildCheck;
var
  Info: THandleFileInformation;
begin
  Result := rcUnavailable;
  if not QueryDirectoryInfo(Root, Info, Failure) then
    Exit;
  Result := rcMismatch;
  if not PlainDirectoryInfo(Info) then
    Failure := FailureAt('directory_type')
  else if DirectoryIdentity(Info) <> Expected then
    Failure := FailureAt('directory_identity')
  else
    Result := rcMatch;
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

function ReadRebuild(const Root: String; var Name: String; var Snapshot: TSetupRecord): TRebuildCheck;
var
  Saved, Prefix: String;
  Separator: Integer;
  Failure: TFailureDetail;
begin
  Result := rcNoRecord;
  if not RegQueryStringValue(HKCU, UninstallKey, RebuildValue, Saved) or (Pos('|', Saved) < 2) then
    Exit;
  Name := Copy(Saved, 1, Pos('|', Saved) - 1);
  if not ValidGeneration(Name) or not PlainDirectory(ExtractFileDir(Root)) then
    Exit;
  Prefix := AttemptIdentity(Root, Name) + '|';
  if CompareText(Copy(Saved, 1, Length(Prefix)), Prefix) <> 0 then
    Exit;
  Delete(Saved, 1, Length(Prefix));
  Separator := Pos('|', Saved);
  if Separator < 2 then
    Exit;
  Result := VerifyRebuildRoot(Root, Copy(Saved, 1, Separator - 1), Failure);
  if Result <> rcMatch then
  begin
    Trace('rebuild_unverified', 'candidate=' + Name + FailureFields(Failure, ''));
    Exit;
  end;
  // Relocation inherits the published version and task choices even though
  // it leaves the interrupted extraction untouched.
  Snapshot := RegisteredSnapshot;
  if RegistrationDigest(Snapshot) <> Copy(Saved, Separator + 1, Length(Saved)) then
  begin
    Trace('attempt_preserved', 'candidate=' + Name + ' reason=registration_changed');
    Result := rcRegistrationChanged;
  end;
end;

function InspectRebuild(const Root: String): TRebuildCheck;
var
  Name: String;
  Snapshot: TSetupRecord;
begin
  Result := ReadRebuild(Root, Name, Snapshot);
end;

function StageRebuildRoot(const Root: String; var Identity: String; var Failure: TFailureDetail): Boolean;
var
  Stage, Registered, Digest: String;
  Info: THandleFileInformation;
begin
  Result := False;
  // Bind the empty directory before exposing it at the registered path. A
  // no-replace rename cannot adopt a folder that returned during confirmation.
  Stage := AddBackslash(ExtractFileDir(Root)) + '.windshare-' + OperationId;
  Digest := RegistrationDigest(BeforeInstall);
  if not CanRecreateLocation(Root) or (InspectOwnership(Registered) <> owMissing) or
    (CompareText(Registered, Root) <> 0) or (RegistrationDigest(RegisteredSnapshot) <> Digest) then
  begin
    Failure := FailureAt('recheck_location');
    Exit;
  end;
  if not CreateDir(Stage) then
  begin
    Failure := FailureAt('create_stage');
    Exit;
  end;
  try
    if not QueryDirectoryInfo(Stage, Info, Failure) then
      Exit;
    if not PlainDirectoryInfo(Info) then
    begin
      Failure := FailureAt('stage_type');
      Exit;
    end;
    Identity := DirectoryIdentity(Info);
    // Inno replaces the uninstall key when it commits extraction. The witness
    // expires with the old registration even if ssPostInstall never runs.
    if not RegWriteStringValue(HKCU, UninstallKey, RebuildValue,
      AttemptIdentity(Root, Candidate) + '|' + Identity + '|' + Digest) then
    begin
      Failure := FailureAt('write_rebuild');
      Exit;
    end;
    Result := Boolean(MoveFileExW(Stage, Root, MOVE_WRITE_THROUGH));
    if not Result then
    begin
      Failure := Win32Failure('rename_stage', DLLGetLastError);
      RegDeleteValue(HKCU, UninstallKey, RebuildValue);
    end;
  finally
    if not Result then
      RemoveDir(Stage);
  end;
end;
