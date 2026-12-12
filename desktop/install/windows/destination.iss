const
  PublishedValue = 'WindSharePublishedGeneration';
  ReceiptFile = 'desktop.id';
  ERROR_INVALID_DRIVE_CODE = 15;
  ERROR_NOT_READY_CODE = 21;
  KEY_QUERY_VALUE_64 = $0101;

type
  TOwnership = (owUnregistered, owVerified, owRecoverable, owMissing, owUnavailable, owConflict);
  TDirectoryRecord = record
    Ownership: TOwnership;
    Root: String;
  end;

function RegOpenKeyExW(Key: LongWord; Path: String; Options, Access: LongWord; var Handle: LongWord): LongInt;
  external 'RegOpenKeyExW@advapi32.dll stdcall';
function RegCloseKey(Handle: LongWord): LongInt;
  external 'RegCloseKey@advapi32.dll stdcall';

function OwnershipName(Ownership: TOwnership): String;
begin
  case Ownership of
    owUnregistered: Result := 'unregistered';
    owVerified: Result := 'verified';
    owRecoverable: Result := 'receipt_missing';
    owMissing: Result := 'location_missing';
    owUnavailable: Result := 'unavailable';
  else
    Result := 'conflict';
  end;
end;

function MissingPath(Code: DWORD): Boolean;
begin
  Result := (Code = ERROR_FILE_NOT_FOUND_CODE) or (Code = ERROR_PATH_NOT_FOUND_CODE);
end;

function InspectOwnership(var Registered: String): TOwnership;
var
  Receipt, Selected, RecordedName, VersionsDir: String;
  Identity: AnsiString;
  Attr, Code, Handle: DWORD;
begin
  Registered := '';
  Result := owConflict;
  if not RegQueryStringValue(HKCU, UninstallKey, 'InstallLocation', Registered) then
  begin
    // A missing value or an unreadable key is not proof that the channel is free.
    Code := RegOpenKeyExW(HKEY_CURRENT_USER, UninstallKey, 0, KEY_QUERY_VALUE_64, Handle);
    if Code = 0 then
      RegCloseKey(Handle)
    else if MissingPath(Code) then
      Result := owUnregistered
    else
      Result := owUnavailable;
    Exit;
  end;
  if (Registered = '') or not PathIsRooted(Registered) then
    Exit;
  Registered := RemoveBackslashUnlessRoot(Registered);
  if ExtractFileDir(Registered) = Registered then
    Exit;
  Attr := GetFileAttributesW(Registered);
  if Attr = INVALID_ATTRIBUTES then
  begin
    Code := DLLGetLastError;
    if MissingPath(Code) or (Code = ERROR_INVALID_DRIVE_CODE) or (Code = ERROR_NOT_READY_CODE) then
      Result := owMissing
    else
      Result := owUnavailable;
    Exit;
  end;
  if (Attr and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) <> FILE_ATTRIBUTE_DIRECTORY then
    Exit;
  Receipt := AddBackslash(Registered) + ReceiptFile;
  Attr := GetFileAttributesW(Receipt);
  if Attr <> INVALID_ATTRIBUTES then
  begin
    if (Attr and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) <> 0 then
      Exit;
    if not LoadStringFromFile(Receipt, Identity) then
      Result := owUnavailable
    else if String(Identity) = DesktopAppId then
      Result := owVerified;
    Exit;
  end;
  if not MissingPath(DLLGetLastError) then
  begin
    Result := owUnavailable;
    Exit;
  end;
  // Recover a lost receipt only when both sides independently identify the
  // same published generation. Never override a conflicting receipt.
  VersionsDir := AddBackslash(Registered) + 'versions';
  if PlainDirectory(VersionsDir) and ReadActiveAt(Registered, Selected) and
    RegQueryStringValue(HKCU, UninstallKey, PublishedValue, RecordedName) and
    (RecordedName = Selected) and (PayloadKind(AddBackslash(VersionsDir) + Selected) <> '') then
    Result := owRecoverable;
end;

function InspectDirectory: TDirectoryRecord;
begin
  Result.Ownership := InspectOwnership(Result.Root);
end;

function IsAvailableDirectory(const Dir: String): Boolean;
var
  Entry: TFindRec;
  Attr: DWORD;
begin
  Result := False;
  // Reserve the CLI's default location even if it has not been installed yet.
  if (CompareText(Dir, ExpandConstant('{localappdata}\Programs\WindShare')) = 0) or
     (ExtractFileDir(Dir) = Dir) or FileExists(Dir) then
    Exit;
  Attr := GetFileAttributesW(Dir);
  if Attr = INVALID_ATTRIBUTES then
  begin
    Result := MissingPath(DLLGetLastError);
    Exit;
  end;
  if not PlainDirectory(Dir) or not FindFirst(AddBackslash(Dir) + '*', Entry) then
    Exit;
  try
    repeat
      if (Entry.Name <> '.') and (Entry.Name <> '..') then
        if (Entry.Name <> 'versions') or not OnlyRetiredExtensions(AddBackslash(Dir) + Entry.Name) then
          Exit;
    until not FindNext(Entry);
  finally
    FindClose(Entry);
  end;
  Result := True;
end;

function ReplacementRequested: Boolean;
begin
  Result := ExpandConstant('{param:REPLACEUNAVAILABLE|0}') = '1';
end;

function DestinationError(const Candidate: String; const Existing: TDirectoryRecord): String;
var
  Dir: String;
begin
  Result := '';
  Dir := RemoveBackslashUnlessRoot(ExpandFileName(Candidate));
  case Existing.Ownership of
    owVerified, owRecoverable:
      if CompareText(Dir, Existing.Root) <> 0 then
        Result := FmtMessage(CustomMessage('KeepLocation'), [Existing.Root]);
    owMissing:
      if (CompareText(Dir, Existing.Root) = 0) or (WizardSilent and not ReplacementRequested) then
        Result := FmtMessage(CustomMessage('LocationMissing'), [Existing.Root])
      else if not IsAvailableDirectory(Dir) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
    owUnregistered:
      if not IsAvailableDirectory(Dir) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
  else
    Result := CustomMessage('InstallRecordError');
  end;
  if Result <> '' then
    Trace('destination_rejected', 'ownership=' + OwnershipName(Existing.Ownership));
end;
