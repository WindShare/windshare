function InstalledDirectory: String;
var
  Dir: String;
  Identity: AnsiString;
begin
  Result := '';
  // Require both the per-user installation record and this channel's local receipt.
  // An old registry entry or a copied application directory alone cannot establish ownership.
  if RegQueryStringValue(HKCU, UninstallKey, 'InstallLocation', Dir) and
     (Dir <> '') and ((GetFileAttributesW(AddBackslash(Dir) + 'desktop.id') and REPARSE_POINT) = 0) and
     LoadStringFromFile(AddBackslash(Dir) + 'desktop.id', Identity) and
     (String(Identity) = DesktopAppId) then
    Result := RemoveBackslashUnlessRoot(Dir);
end;

function IsAvailableDirectory(const Dir: String): Boolean;
var
  Entry: TFindRec;
begin
  Result := False;
  // Reserve the CLI's default location even if it has not been installed yet.
  if (CompareText(Dir, ExpandConstant('{localappdata}\Programs\WindShare')) = 0) or
     (ExtractFileDir(Dir) = Dir) or FileExists(Dir) then
    Exit;
  if DirExists(Dir) then
  begin
    if not FindFirst(AddBackslash(Dir) + '*', Entry) then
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
  end;
  Result := True;
end;

function DestinationError(const Candidate: String): String;
var
  Dir, Installed: String;
begin
  Result := '';
  Dir := RemoveBackslashUnlessRoot(ExpandFileName(Candidate));
  Installed := InstalledDirectory;
  if Installed <> '' then
  begin
    // Two roots under one AppId would share a single uninstaller and Explorer registration.
    if CompareText(Dir, Installed) <> 0 then
      Result := FmtMessage(CustomMessage('KeepLocation'), [Installed]);
  end
  else if not IsAvailableDirectory(Dir) then
    Result := FmtMessage(CustomMessage('FolderConflict'), [Dir]);
  if Result <> '' then
    Trace('destination_rejected', 'reason=folder_conflict');
end;
