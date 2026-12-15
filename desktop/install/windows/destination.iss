const
  PublishedValue = 'WindSharePublishedGeneration';
  ReceiptFile = 'desktop.id';
  ERROR_INVALID_DRIVE_CODE = 15;
  ERROR_NOT_READY_CODE = 21;
  KEY_QUERY_VALUE_64 = $0101;

type
  TOwnership = (owUnregistered, owVerified, owRecoverable, owMissing, owRebuilding, owUnavailable, owUnverified, owConflict);
  TAttemptOrigin = (aoFirstInstall, aoRebuild);
  TRebuildCheck = (rcNoRecord, rcMatch, rcMismatch, rcUnavailable, rcRegistrationChanged);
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
    owRebuilding: Result := 'rebuild_interrupted';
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

function InspectRebuild(const Root: String): TRebuildCheck; forward;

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
  // Inno extracts desktop.id before it commits the uninstaller. A partial
  // rebuild must not be mistaken for a published installation at that point.
  case InspectRebuild(Registered) of
    rcMatch: Result := owRebuilding;
    rcRegistrationChanged: Result := owConflict;
    rcUnavailable: Result := owUnavailable;
    // A different directory may be the original installation restored from backup.
    rcNoRecord, rcMismatch: Result := InspectReceipt(Registered);
  end;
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

function IsInPlaceRecovery(const Candidate: String; const Directory: TDirectoryRecord): Boolean;
begin
  Result := (Directory.Ownership in [owMissing, owRebuilding]) and (Candidate <> '') and
    (CompareText(RemoveBackslashUnlessRoot(ExpandFileName(Candidate)), Directory.Root) = 0);
end;

function ReplacementRequested(const Candidate: String; const Directory: TDirectoryRecord): Boolean;
begin
  Result := ExpandConstant('{param:REPLACEUNAVAILABLE|0}') = '1';
  // Inno can reuse the previous path without /DIR. A relocation script must
  // never recreate a missing installation just because it inherited that path.
  if Result and IsInPlaceRecovery(Candidate, Directory) then
    Result := IsInPlaceRecovery(ExpandConstant('{param:DIR|}'), Directory);
end;

function CanRecreateLocation(const Dir: String): Boolean;
begin
  // Only the final folder may be missing. An absent drive can also report
  // path-not-found, and a redirected parent may lead somewhere unexpected.
  Result := PlainDirectory(ExtractFileDir(Dir)) and
    (GetFileAttributesW(Dir) = INVALID_ATTRIBUTES) and MissingPath(DLLGetLastError);
end;

function ConfirmLocationRecovery(const Candidate: String; const Directory: TDirectoryRecord): Boolean;
var
  Prompt: String;
begin
  Result := True;
  if not (Directory.Ownership in [owMissing, owRebuilding]) or ReplacementRequested(Candidate, Directory) then
    Exit;
  if (Directory.Ownership = owRebuilding) and IsInPlaceRecovery(Candidate, Directory) then
    Prompt := CustomMessage('ConfirmRetry')
  else if IsInPlaceRecovery(Candidate, Directory) then
    Prompt := CustomMessage('ConfirmReinstall')
  else
    Prompt := CustomMessage('ConfirmReplacement');
  Result := SuppressibleMsgBox(FmtMessage(Prompt, [Directory.Root]),
    mbConfirmation, MB_YESNO or MB_DEFBUTTON2, IDNO) = IDYES;
end;

function OwnershipProblem(const Directory: TDirectoryRecord): String;
begin
  if Directory.Ownership = owMissing then
    Result := FmtMessage(CustomMessage('LocationMissing'), [Directory.Root])
  else if (Directory.Ownership in [owConflict, owUnverified, owRebuilding]) and (Directory.Root <> '') and
    PlainDirectory(Directory.Root) then
    Result := FmtMessage(CustomMessage('UnverifiedFolder'), [Directory.Root])
  else
    Result := CustomMessage('InstallRecordError');
end;

function CanRetryAttempt(const Root: String; Origin: TAttemptOrigin): Boolean; forward;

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
    owMissing, owRebuilding:
      if WizardSilent and not ReplacementRequested(Dir, Existing) then
        Result := OwnershipProblem(Existing)
      else if IsInPlaceRecovery(Dir, Existing) then
      begin
        if (Existing.Ownership = owMissing) and not CanRecreateLocation(Dir) then
          Result := OwnershipProblem(Existing)
        else if (Existing.Ownership = owRebuilding) and not CanRetryAttempt(Existing.Root, aoRebuild) then
          Result := FmtMessage(CustomMessage('RebuildBlocked'), [Existing.Root]);
      end
      else if not IsAvailableDirectory(Dir) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
    owUnregistered:
      if not IsAvailableDirectory(Dir) and not CanRetryAttempt(Dir, aoFirstInstall) then
        Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
  else
    Result := OwnershipProblem(Existing);
  end;
  if Result <> '' then
    Trace('destination_rejected', 'ownership=' + OwnershipName(Existing.Ownership));
end;
