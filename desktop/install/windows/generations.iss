const
  PayloadMarker = '.windshare';
  RetiredMarker = '.windshare-retired';
  ShellLibrary = 'windshare_shell.dll';
  AssetList = 'resources.resfiles';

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

function CopyFileW(ExistingPath, NewPath: String; FailIfExists: BOOL): BOOL;
  external 'CopyFileW@kernel32.dll stdcall';

function ReplaceStagedFile(const Temp, Dest, Step: String; var Failure: TFailureDetail): Boolean;
begin
  Result := Boolean(MoveFileExW(Temp, Dest, MOVE_REPLACE or MOVE_WRITE_THROUGH));
  // Cleanup and rollback also call Windows. Preserve the original failure first.
  if not Result then
    Failure := Win32Failure(Step, DLLGetLastError);
end;

function InstallLauncher(const Name: String; var Failure: TFailureDetail): Boolean;
var
  Src, Dest, Temp: String;
begin
  Dest := ExpandConstant('{app}\windshare.exe');
  if Name = '' then
  begin
    Result := not FileExists(Dest) or Boolean(DeleteFileW(Dest));
    if not Result then
      Failure := Win32Failure('remove_launcher', DLLGetLastError);
    Exit;
  end;
  Src := Payload(Name) + '\windshare.exe';
  Temp := Payload(Name) + '\launcher.tmp';
  Result := Boolean(CopyFileW(Src, Temp, False));
  if not Result then
    Failure := Win32Failure('copy_launcher', DLLGetLastError)
  else
    Result := ReplaceStagedFile(Temp, Dest, 'replace_launcher', Failure);
  if not Result then
    DeleteFile(Temp);
end;

function WriteSelector(const Name, Destination: String; var Failure: TFailureDetail): Boolean;
var
  Temp: String;
begin
  // A reader sees either complete generation. Never truncate the live selector in place.
  // A recovered Explorer provider may live in an older, user-modified folder.
  // Always stage writes in the fresh candidate directory.
  Temp := Payload(Candidate) + '\active.tmp';
  Result := SaveStringToFile(Temp, AnsiString(Name), False);
  if not Result then
    Failure := FailureAt('stage_selector')
  else
    Result := ReplaceStagedFile(Temp, Destination, 'replace_selector', Failure);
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
function MarkedPayloadKind(const Dir, FileName: String): String;
var
  Receipt: AnsiString;
  Marker, Kind, Mode: String;
begin
  Result := '';
  Marker := AddBackslash(Dir) + FileName;
  if not PlainDirectory(Dir) or ((GetFileAttributesW(Marker) and REPARSE_POINT) <> 0) or
    not LoadStringFromFile(Marker, Receipt) then
    Exit;
  Mode := GenerationMode(ExtractFileName(Dir));
  Kind := Copy(String(Receipt), Length(DesktopAppId) + 2, Length(Receipt));
  if ((Mode = 'none') or (Mode = Kind)) and (String(Receipt) = DesktopAppId + ':' + Kind) and
    ((Kind = 'classic') or (Kind = 'manifest') or (Kind = 'msix')) then
    Result := Kind;
end;

function PayloadKind(const Dir: String): String;
begin
  Result := MarkedPayloadKind(Dir, PayloadMarker);
end;

// Removal and admission of a retired directory must agree on the exact files
// owned by each package.
procedure CollectPayloadFiles(const Dir, Kind: String; Files: TStringList);
begin
  Files.Add('active.tmp');
  Files.Add('launcher.tmp');
  Files.Add('windshare.exe');
  Files.Add('windshare-probe.exe');
  Files.Add('windshare_desktop.dll');
  Files.Add('windshare_host.dll');
  Files.Add(ShellLibrary);
  Files.Add('windshare.ico');
  if Kind = 'classic' then
    Exit;
  Files.Add('resources.pri');
  Files.Add('register-identity.ps1');
  if Kind = 'msix' then
    Files.Add('identity.msix');
  if PlainDirectory(Dir + '\identity') then
  begin
    Files.Add('identity\identity.json');
    if Kind = 'manifest' then
      Files.Add('identity\AppxManifest.xml');
  end;
end;

// The writable MakePRI list can only name direct PNG children of Assets.
function CollectAssets(const Dir: String; Files: TStringList): Boolean;
var
  Receipt, Asset, Leaf: String;
  Images: TArrayOfString;
  Attr: DWORD;
  I: Integer;
begin
  Receipt := AddBackslash(Dir) + AssetList;
  Attr := GetFileAttributesW(Receipt);
  if Attr = INVALID_ATTRIBUTES then
  begin
    Result := MissingPath(DLLGetLastError);
    Exit;
  end;
  Result := not ReplacedFile(Attr) and LoadStringsFromFile(Receipt, Images);
  if not Result or not PlainDirectory(Dir + '\Assets') then
    Exit;
  for I := 0 to GetArrayLength(Images) - 1 do
  begin
    Asset := Images[I];
    Leaf := ExtractFileName(Asset);
    if (Asset = 'Assets\' + Leaf) and (Pos('/', Leaf) = 0) and
      (Pos(':', Leaf) = 0) and (ExtractFileExt(Leaf) = '.png') then
      Files.Add(Asset);
  end;
end;

function HasListedChildren(const Folder: String; Files: TStringList): Boolean;
var
  I: Integer;
begin
  Result := True;
  for I := 0 to Files.Count - 1 do
    if ExtractFileDir(Files[I]) = Folder then
      Exit;
  Result := False;
end;

function OnlyListedFiles(const Dir, Prefix: String; Files: TStringList): Boolean;
var
  Entry: TFindRec;
  Relative: String;
begin
  Result := False;
  if not PlainDirectory(Dir) or not FindFirst(AddBackslash(Dir) + '*', Entry) then
    Exit;
  try
    repeat
      if (Entry.Name = '.') or (Entry.Name = '..') then
        Continue;
      if (Entry.Attributes and REPARSE_POINT) <> 0 then
        Exit;
      Relative := Prefix + Entry.Name;
      if (Entry.Attributes and FILE_ATTRIBUTE_DIRECTORY) <> 0 then
      begin
        if not HasListedChildren(Relative, Files) or
          not OnlyListedFiles(AddBackslash(Dir) + Entry.Name, Relative + '\', Files) then
          Exit;
      end
      else if Files.IndexOf(Relative) < 0 then
        Exit;
    until not FindNext(Entry);
    Result := True;
  finally
    FindClose(Entry);
  end;
end;

function OnlyRetiredPayload(const Dir: String): Boolean;
var
  Files: TStringList;
  Kind: String;
begin
  Result := False;
  Files := TStringList.Create;
  try
    Kind := MarkedPayloadKind(Dir, RetiredMarker);
    if Kind <> '' then
    begin
      CollectPayloadFiles(Dir, Kind, Files);
      Files.Add(RetiredMarker);
      if Kind <> 'classic' then
      begin
        if not CollectAssets(Dir, Files) then
          Exit;
        Files.Add(AssetList);
      end;
    end
    else
    begin
      // A normal receipt may accompany an Explorer DLL still mapped at
      // uninstall. It never authorizes taking over a copied application.
      if PayloadKind(Dir) = '' then
        Exit;
      Files.Add(PayloadMarker);
      Files.Add(ShellLibrary);
    end;
    Result := OnlyListedFiles(Dir, '', Files);
  finally
    Files.Free;
  end;
end;

function OnlyRetiredGenerations(const Dir: String): Boolean;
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
        if not ValidGeneration(Entry.Name) or not OnlyRetiredPayload(AddBackslash(Dir) + Entry.Name) then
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
  Failure: String;
begin
  if DeleteInstalledFile(AddBackslash(Payload(Name)) + FileName, Failure) then
    Exit;
  Deferred := True;
  Trace('retire_deferred', 'generation=' + Name + ' file=' + FileName +
    ' reason=' + Failure + ' recovery=retry_on_next_setup');
end;

procedure RetireAssets(const Name, Dir: String; var Deferred: Boolean);
var
  Images: TStringList;
  I: Integer;
  ImagesBusy: Boolean;
begin
  Images := TStringList.Create;
  try
    if not CollectAssets(Dir, Images) then
    begin
      Deferred := True;
      Trace('retire_deferred', 'generation=' + Name + ' reason=asset_receipt_unreadable recovery=restore_receipt_and_retry');
      Exit;
    end;
    ImagesBusy := False;
    for I := 0 to Images.Count - 1 do
      RetireFile(Name, Images[I], ImagesBusy);
  finally
    Images.Free;
  end;
  if PlainDirectory(Dir + '\Assets') then
    RemoveDir(Dir + '\Assets');
  // An unrelated lock (notably Explorer's DLL) must not retain the asset list.
  if ImagesBusy then
    Deferred := True
  else
    RetireFile(Name, AssetList, Deferred);
end;

procedure Retire(const Name: String);
var
  Dir, Kind, Marker: String;
  Files: TStringList;
  I: Integer;
  Deferred: Boolean;
begin
  if not ValidGeneration(Name) or not PlainDirectory(Versions) then
    Exit;
  Dir := Payload(Name);
  Marker := PayloadMarker;
  Kind := PayloadKind(Dir);
  if Kind = '' then
  begin
    Marker := RetiredMarker;
    Kind := MarkedPayloadKind(Dir, Marker);
    if Kind = '' then
      Exit;
  end;
  if HasRunningAppFiles(Dir) then
  begin
    Trace('retire_deferred', 'generation=' + Name + ' reason=running recovery=close_and_retry');
    Exit;
  end;
  Files := TStringList.Create;
  try
    Deferred := False;
    CollectPayloadFiles(Dir, Kind, Files);
    for I := 0 to Files.Count - 1 do
      RetireFile(Name, Files[I], Deferred);
  finally
    Files.Free;
  end;
  if Kind <> 'classic' then
  begin
    if PlainDirectory(Dir + '\identity') then
    begin
      if (Kind = 'manifest') and PlainDirectory(Dir + '\identity\microsoft.system.package.metadata') then
        RemoveDir(Dir + '\identity\microsoft.system.package.metadata');
      RemoveDir(Dir + '\identity');
    end;
    RetireAssets(Name, Dir, Deferred);
  end;
  if not Deferred then
  begin
    RetireFile(Name, Marker, Deferred);
    if not Deferred then
      RemoveDir(Dir);
  end
  else if IsUninstaller and (Marker = PayloadMarker) and not OnlyRetiredPayload(Dir) then
  begin
    // Once Inno removes its registration, distinguish deferred payloads from
    // copied live generations. Never overwrite a pre-existing retirement marker.
    if not RenameFile(AddBackslash(Dir) + Marker, AddBackslash(Dir) + RetiredMarker) then
      Trace('retirement_record_failed', 'generation=' + Name + ' recovery=check_access');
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
