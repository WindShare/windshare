const
  PackageVersion = '{#InstallerVersion}';
  PackageMode = '{#InstallerMode}';
  ReleaseChannel = {#IsRelease};
  MOVE_REPLACE = 1;
  MOVE_WRITE_THROUGH = 8;
  REPARSE_POINT = $400;
  INVALID_ATTRIBUTES = $FFFFFFFF;

var
  Previous, Candidate: String;
  Verified, PublicationFailed: Boolean;

function MoveFileExW(FromPath, ToPath: String; Flags: DWORD): BOOL;
  external 'MoveFileExW@kernel32.dll stdcall';

function GetFileAttributesW(Path: String): DWORD;
  external 'GetFileAttributesW@kernel32.dll stdcall';

function PlainDirectory(const Path: String): Boolean;
var
  Attr: DWORD;
begin
  Attr := GetFileAttributesW(Path);
  Result := (Attr <> INVALID_ATTRIBUTES) and ((Attr and REPARSE_POINT) = 0) and DirExists(Path);
end;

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

function ReadActive(var Name: String): Boolean;
var
  Data: AnsiString;
begin
  Name := '';
  Result := not FileExists(ActiveFile);
  if Result then
    Exit;
  if LoadStringFromFile(ActiveFile, Data) and ValidGeneration(String(Data)) then
  begin
    Name := String(Data);
    Result := True;
  end;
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

function Publish(const Name: String): Boolean;
var
  Temp: String;
begin
  // A reader sees either complete generation. Never truncate the live selector in place.
  Temp := Payload(Name) + '\active.tmp';
  Result := SaveStringToFile(Temp, AnsiString(Name), False) and
    Boolean(MoveFileExW(Temp, ActiveFile, MOVE_REPLACE or MOVE_WRITE_THROUGH));
  if not Result then
    DeleteFile(Temp);
end;

function IsDowngrade(const Existing: String): Boolean;
var
  Installed, Requested: Int64;
begin
  Result := (Existing <> '') and ReleaseChannel and
    StrToVersion(GenerationVersion(Existing), Installed) and StrToVersion(PackageVersion, Requested) and
    (ComparePackedVersion(Installed, Requested) > 0) and
    (ExpandConstant('{param:ALLOWDOWNGRADE|0}') <> '1');
end;

function NewGeneration: String;
var
  Mode: String;
begin
  Mode := 'none';
  if WizardIsTaskSelected('contextmenu') then
    Mode := PackageMode;
  // A repair of an identical build must never reuse a damaged or partly populated folder.
  repeat
    Result := PackageVersion + '-' + GetDateTimeString('yyyymmddhhnnsszzz', #0, #0) +
      IntToStr(Random(1000000)) + '-' + Mode;
  until not DirExists(Payload(Result));
end;

function OwnedPayload(const Dir: String): Boolean;
var
  Owner: AnsiString;
begin
  Result := PlainDirectory(Dir) and LoadStringFromFile(Dir + '\.windshare', Owner) and
    (String(Owner) = DesktopAppId);
end;

function OnlyExtension(const Dir: String): Boolean;
var
  Entry: TFindRec;
begin
  Result := False;
  if not OwnedPayload(Dir) or not FindFirst(AddBackslash(Dir) + '*', Entry) then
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

procedure Retire(const Name: String);
var
  Dir, Marker: String;
begin
  if not ValidGeneration(Name) or not PlainDirectory(Versions) then
    Exit;
  Dir := Payload(Name);
  Marker := Dir + '\.windshare';
  if not OwnedPayload(Dir) then
    Exit;
  if HasRunningAppFiles(Dir) then
  begin
    Log('event=desktop_retire_deferred reason=running generation=' + Name);
    Exit;
  end;
  // Only generation-owned files may be removed. Explorer can retain the DLL long after
  // registration switches, so keep the ownership marker until the next sweep.
  DeleteFile(Dir + '\active.tmp');
  DeleteFile(Dir + '\launcher.tmp');
  DeleteFile(Dir + '\windshare.exe');
  DeleteFile(Dir + '\windshare-launcher.exe');
  DeleteFile(Dir + '\windshare_host.dll');
  DeleteFile(Dir + '\windshare_shell.dll');
  DeleteFile(Dir + '\windshare.ico');
  DeleteFile(Dir + '\resources.pri');
  DeleteFile(Dir + '\identity.msix');
  DeleteFile(Dir + '\register-identity.ps1');
  if PlainDirectory(Dir + '\identity') then
  begin
    DeleteFile(Dir + '\identity\identity.json');
    DeleteFile(Dir + '\identity\AppxManifest.xml');
    if PlainDirectory(Dir + '\identity\microsoft.system.package.metadata') then
      DelTree(Dir + '\identity\microsoft.system.package.metadata', True, True, True);
    RemoveDir(Dir + '\identity');
  end;
  if PlainDirectory(Dir + '\Assets') then
  begin
    DelTree(Dir + '\Assets\logo-*.png', False, True, False);
    RemoveDir(Dir + '\Assets');
  end;
  if FileExists(Dir + '\windshare_shell.dll') or FileExists(Dir + '\windshare.exe') or
    FileExists(Dir + '\windshare_host.dll') then
    Log('event=desktop_retire_deferred reason=locked generation=' + Name)
  else
  begin
    DeleteFile(Marker);
    RemoveDir(Dir);
  end;
end;

procedure Sweep(const Keep: String);
var
  Entry: TFindRec;
begin
  if not PlainDirectory(Versions) then
    Exit;
  if FindFirst(AddBackslash(Versions) + '*', Entry) then
  begin
    try
      repeat
        if (Entry.Name <> Keep) and ((Entry.Attributes and FILE_ATTRIBUTE_DIRECTORY) <> 0) then
          Retire(Entry.Name);
      until not FindNext(Entry);
    finally
      FindClose(Entry);
    end;
  end;
  RemoveDir(Versions);
end;
