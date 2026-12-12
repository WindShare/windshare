const
  PublishedValue = 'WindSharePublishedGeneration';
  ReceiptFile = 'desktop.id';
  ERROR_INVALID_DRIVE_CODE = 15;
  ERROR_NOT_READY_CODE = 21;
  KEY_QUERY_VALUE_64 = $0101;

type
  TOwnership = (owUnregistered, owVerified, owRecoverable, owMissing, owUnavailable, owUnverified, owConflict);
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
    owRecoverable: Result := 'corroborated';
    owUnverified: Result := 'unverified';
    owMissing: Result := 'location_missing';
    owUnavailable: Result := 'unavailable';
  else
    Result := 'conflict';
  end;
end;

function CorroboratePublication(const Root: String): TOwnership;
var
  Selected, RecordedName, VersionsDir: String;
begin
  // A copy of the program files carries the same channel ID. Only the exact
  // generation published for this user can corroborate a lost local receipt.
  Result := owUnverified;
  VersionsDir := AddBackslash(Root) + 'versions';
  if not PlainDirectory(VersionsDir) or not ReadActiveAt(Root, Selected) or
    not RegQueryStringValue(HKCU, UninstallKey, PublishedValue, RecordedName) or
    not ValidGeneration(RecordedName) then
    Exit;
  if RecordedName <> Selected then
    Result := owConflict
  else if PayloadKind(AddBackslash(VersionsDir) + Selected) <> '' then
    Result := owRecoverable;
end;

function InspectReceipt(const Root: String): TOwnership;
var
  Receipt, Damage: String;
  Identity: AnsiString;
  Attr: DWORD;
begin
  Result := owUnavailable;
  Receipt := AddBackslash(Root) + ReceiptFile;
  Attr := GetFileAttributesW(Receipt);
  if Attr = INVALID_ATTRIBUTES then
  begin
    if not MissingPath(DLLGetLastError) then
      Exit;
    Damage := 'missing';
  end
  else
  begin
    Result := owConflict;
    if ReplacedFile(Attr) then
      Exit;
    if not LoadStringFromFile(Receipt, Identity) then
    begin
      Result := owUnavailable;
      Exit;
    end;
    if String(Identity) = DesktopAppId then
    begin
      Result := owVerified;
      Exit;
    end;
    // A zero-length or truncated write conveys no contrary identity. Never
    // reinterpret an unrelated file or another channel's receipt as damage.
    if String(Identity) <> Copy(DesktopAppId, 1, Length(Identity)) then
      Exit;
    Damage := 'truncated';
  end;
  Result := CorroboratePublication(Root);
  Trace('receipt_checked', 'reason=' + Damage + ' ownership=' + OwnershipName(Result));
end;

function DedicatedLocation(const Dir: String): Boolean;
begin
  // A stale registration cannot turn a drive root or the CLI directory into a Desktop installation.
  Result := (Dir <> '') and PathIsRooted(Dir) and (ExtractFileDir(Dir) <> Dir) and
    (CompareText(Dir, ExpandConstant('{localappdata}\Programs\WindShare')) <> 0);
end;

function InspectOwnership(var Registered: String): TOwnership;
var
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
  Registered := RemoveBackslashUnlessRoot(Registered);
  if not DedicatedLocation(Registered) then
  begin
    Registered := '';
    Exit;
  end;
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
  Result := InspectReceipt(Registered);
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
  if not DedicatedLocation(Dir) or FileExists(Dir) then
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
        if (Entry.Name <> 'versions') or not OnlyRetiredGenerations(AddBackslash(Dir) + Entry.Name) then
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

function OwnershipProblem(const Directory: TDirectoryRecord): String;
begin
  if Directory.Ownership = owMissing then
    Result := FmtMessage(CustomMessage('LocationMissing'), [Directory.Root])
  else if (Directory.Ownership in [owConflict, owUnverified]) and (Directory.Root <> '') and
    PlainDirectory(Directory.Root) then
    Result := FmtMessage(CustomMessage('UnverifiedFolder'), [Directory.Root])
  else
    Result := CustomMessage('InstallRecordError');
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
        Result := OwnershipProblem(Existing)
      else if not IsAvailableDirectory(Dir) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
    owUnregistered:
      if not IsAvailableDirectory(Dir) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
  else
    Result := OwnershipProblem(Existing);
  end;
  if Result <> '' then
    Trace('destination_rejected', 'ownership=' + OwnershipName(Existing.Ownership));
end;
