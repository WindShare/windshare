var
  Previous, Candidate: String;

function ActiveFile: String;
begin
  Result := ExpandConstant('{app}\windshare-active');
end;

function Versions: String;
begin
  Result := ExpandConstant('{app}\versions');
end;

function Payload(const Name: String): String;
begin
  Result := AddBackslash(Versions) + Name;
end;

function CandidateDir(Param: String): String;
begin
  Result := Payload(Candidate);
end;

function GenerationMode(const Name: String): String;
begin
  if Name = '' then
    Result := 'none'
  else
  begin
    Result := Copy(Name, Pos('-', Name) + 1, Length(Name));
    Result := Copy(Result, Pos('-', Result) + 1, Length(Result));
  end;
end;

function GenerationVersion(const Name: String): String;
begin
  Result := Copy(Name, 1, Pos('-', Name) - 1);
end;

function ValidGeneration(const Name: String): Boolean;
var
  Mode, Id, Version: String;
  I: Integer;
  Packed: Int64;
begin
  Result := False;
  Mode := GenerationMode(Name);
  if not ((Mode = 'classic') or (Mode = 'none') or (Mode = 'manifest') or (Mode = 'msix')) then
    Exit;
  Version := GenerationVersion(Name);
  if not StrToVersion(Version, Packed) then
    Exit;
  if VersionToStr(Packed) <> Version then
    Exit;
  Id := Copy(Name, Length(Version) + 2, Length(Name) - Length(Mode) - Length(Version) - 2);
  if Id = '' then
    Exit;
  for I := 1 to Length(Id) do
    if (Id[I] < '0') or (Id[I] > '9') then
      Exit;
  Result := True;
end;

function ReadGeneration(const Selector: String; var Name: String): Boolean;
var
  Data: AnsiString;
begin
  Name := '';
  Result := False;
  if ((GetFileAttributesW(Selector) and REPARSE_POINT) = 0) and
    LoadStringFromFile(Selector, Data) and ValidGeneration(String(Data)) then
  begin
    Name := String(Data);
    Result := True;
  end;
end;

function ReadActiveAt(const Root: String; var Name: String): Boolean;
begin
  Result := ReadGeneration(AddBackslash(Root) + 'windshare-active', Name);
end;

function IntegrationFile: String;
begin
  Result := ExpandConstant('{app}\windshare-integration');
end;

function InstallLauncher(const Name: String): Boolean;
var
  Src, Dest, Temp: String;
begin
  Dest := ExpandConstant('{app}\windshare.exe');
  if Name = '' then
  begin
    Result := not FileExists(Dest) or DeleteFile(Dest);
    Exit;
  end;
  Src := Payload(Name) + '\windshare-launcher.exe';
  Temp := Payload(Name) + '\launcher.tmp';
  Result := FileCopy(Src, Temp, False) and
    Boolean(MoveFileExW(Temp, Dest, MOVE_REPLACE or MOVE_WRITE_THROUGH));
  if not Result then
    DeleteFile(Temp);
end;

function WriteSelector(const Name, Destination: String): Boolean;
var
  Temp: String;
begin
  // A reader sees either complete generation. Never truncate the live selector in place.
  Temp := Payload(Name) + '\active.tmp';
  Result := SaveStringToFile(Temp, AnsiString(Name), False) and
    Boolean(MoveFileExW(Temp, Destination, MOVE_REPLACE or MOVE_WRITE_THROUGH));
  if not Result then
    DeleteFile(Temp);
end;

function NewGeneration(const Mode: String): String;
begin
  // A repair of an identical build must never reuse a damaged or partly populated folder.
  repeat
    Result := PackageVersion + '-' + GetDateTimeString('yyyymmddhhnnsszzz', #0, #0) +
      IntToStr(Random(1000000)) + '-' + Mode;
  until not DirExists(Payload(Result));
end;

// A sparse build can have shell integration disabled. The registration mode
// in the selector cannot tell us which files that build installed.
function PayloadKind(const Dir: String): String;
var
  Receipt: AnsiString;
  Marker, Kind, Mode: String;
begin
  Result := '';
  Marker := Dir + '\.windshare';
  if not PlainDirectory(Dir) or ((GetFileAttributesW(Marker) and REPARSE_POINT) <> 0) or
    not LoadStringFromFile(Marker, Receipt) then
    Exit;
  Mode := GenerationMode(ExtractFileName(Dir));
  Kind := Copy(String(Receipt), Length(DesktopAppId) + 2, Length(Receipt));
  if ((Mode = 'none') or (Mode = Kind)) and (String(Receipt) = DesktopAppId + ':' + Kind) and
    ((Kind = 'classic') or (Kind = 'manifest') or (Kind = 'msix')) then
    Result := Kind;
end;

function OnlyExtension(const Dir: String): Boolean;
var
  Entry: TFindRec;
begin
  Result := False;
  if (PayloadKind(Dir) = '') or not FindFirst(AddBackslash(Dir) + '*', Entry) then
    Exit;
  try
    repeat
      if (Entry.Name <> '.') and (Entry.Name <> '..') then
        if ((Entry.Attributes and (FILE_ATTRIBUTE_DIRECTORY or REPARSE_POINT)) <> 0) or
          ((Entry.Name <> '.windshare') and (Entry.Name <> 'windshare_shell.dll')) then
          Exit;
    until not FindNext(Entry);
    Result := True;
  finally
    FindClose(Entry);
  end;
end;

// After uninstall the registry receipt is gone. A still-mapped DLL must not block
// reinstall, but a copied receipt in a shared folder must never authorize takeover.
function OnlyRetiredExtensions(const Dir: String): Boolean;
var
  Entry: TFindRec;
  Found: Boolean;
begin
  Result := False;
  Found := False;
  if not PlainDirectory(Dir) or not FindFirst(AddBackslash(Dir) + '*', Entry) then
    Exit;
  try
    repeat
      if (Entry.Name <> '.') and (Entry.Name <> '..') then
      begin
        if not ValidGeneration(Entry.Name) or not OnlyExtension(AddBackslash(Dir) + Entry.Name) then
          Exit;
        Found := True;
      end;
    until not FindNext(Entry);
    Result := Found;
  finally
    FindClose(Entry);
  end;
end;

procedure RetireFile(const Name, FileName: String; var Deferred: Boolean);
var
  Failure, Recovery: String;
begin
  if DeleteInstalledFile(AddBackslash(Payload(Name)) + FileName, Failure) then
    Exit;
  Deferred := True;
  if OperationAction = 'uninstall' then
    Recovery := 'check_access_and_remove_manually'
  else
    Recovery := 'retry_on_next_setup';
  Trace('retire_deferred', 'generation=' + Name + ' file=' + FileName +
    ' reason=' + Failure + ' recovery=' + Recovery);
end;

// MakePRI already records exactly which images the package ships. The list
// lives in a writable directory, so accept only direct PNG children of Assets.
procedure RetireAssets(const Name: String; var Deferred: Boolean);
var
  Dir, Receipt, Asset, Leaf: String;
  Files: TArrayOfString;
  I: Integer;
  ImagesBusy: Boolean;
begin
  Dir := Payload(Name);
  Receipt := Dir + '\resources.resfiles';
  if not FileExists(Receipt) then
    Exit;
  if ((GetFileAttributesW(Receipt) and REPARSE_POINT) <> 0) or
    not LoadStringsFromFile(Receipt, Files) then
  begin
    Deferred := True;
    Trace('retire_deferred', 'generation=' + Name + ' reason=asset_receipt_unreadable recovery=restore_receipt_and_retry');
    Exit;
  end;
  ImagesBusy := False;
  if PlainDirectory(Dir + '\Assets') then
  begin
    for I := 0 to GetArrayLength(Files) - 1 do
    begin
      Asset := Files[I];
      Leaf := ExtractFileName(Asset);
      if (Asset <> 'Assets\' + Leaf) or (Pos('/', Leaf) <> 0) or
        (Pos(':', Leaf) <> 0) or (ExtractFileExt(Leaf) <> '.png') then
        Continue;
      RetireFile(Name, Asset, ImagesBusy);
    end;
    RemoveDir(Dir + '\Assets');
  end;
  // Keep the receipt for a later sweep only when its own files need a retry.
  if ImagesBusy then
    Deferred := True
  else
    RetireFile(Name, 'resources.resfiles', Deferred);
end;

procedure Retire(const Name: String);
var
  Dir, Kind: String;
  Deferred: Boolean;
begin
  if not ValidGeneration(Name) or not PlainDirectory(Versions) then
    Exit;
  Dir := Payload(Name);
  Kind := PayloadKind(Dir);
  if Kind = '' then
    Exit;
  if HasRunningAppFiles(Dir) then
  begin
    Trace('retire_deferred', 'generation=' + Name + ' reason=running recovery=close_and_retry');
    Exit;
  end;
  // Only generation-owned files may be removed. Explorer can retain the DLL long after
  // registration switches, so keep the ownership marker until the next sweep.
  Deferred := False;
  RetireFile(Name, 'active.tmp', Deferred);
  RetireFile(Name, 'launcher.tmp', Deferred);
  RetireFile(Name, 'windshare.exe', Deferred);
  RetireFile(Name, 'windshare-launcher.exe', Deferred);
  RetireFile(Name, 'windshare_host.dll', Deferred);
  RetireFile(Name, 'windshare_shell.dll', Deferred);
  RetireFile(Name, 'windshare.ico', Deferred);
  if Kind <> 'classic' then
  begin
    RetireFile(Name, 'resources.pri', Deferred);
    RetireFile(Name, 'register-identity.ps1', Deferred);
    if Kind = 'msix' then
      RetireFile(Name, 'identity.msix', Deferred);
    if PlainDirectory(Dir + '\identity') then
    begin
      RetireFile(Name, 'identity\identity.json', Deferred);
      if Kind = 'manifest' then
      begin
        RetireFile(Name, 'identity\AppxManifest.xml', Deferred);
        if PlainDirectory(Dir + '\identity\microsoft.system.package.metadata') then
          RemoveDir(Dir + '\identity\microsoft.system.package.metadata');
      end;
      RemoveDir(Dir + '\identity');
    end;
    RetireAssets(Name, Deferred);
  end;
  if not Deferred then
  begin
    RetireFile(Name, '.windshare', Deferred);
    if not Deferred then
      RemoveDir(Dir);
  end;
end;

procedure Sweep(const Active, Integrated: String);
var
  Entry: TFindRec;
begin
  if not PlainDirectory(Versions) then
    Exit;
  if FindFirst(AddBackslash(Versions) + '*', Entry) then
  begin
    try
      repeat
        if (Entry.Name <> Active) and (Entry.Name <> Integrated) and ((Entry.Attributes and FILE_ATTRIBUTE_DIRECTORY) <> 0) then
          Retire(Entry.Name);
      until not FindNext(Entry);
    finally
      FindClose(Entry);
    end;
  end;
  RemoveDir(Versions);
end;
