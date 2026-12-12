const
  StartMenuLink = 'start_menu';
  DesktopLink = 'desktop';

function ManagedShortcut(const Path, Root: String; var Link: Variant): Boolean;
var
  Shell: Variant;
begin
  Result := False;
  if (GetFileAttributesW(Path) and REPARSE_POINT) <> 0 then
    Exit;
  // A user can replace an installer link with a custom command of the same name.
  Shell := CreateOleObject('WScript.Shell');
  Link := Shell.CreateShortcut(Path);
  Result := (CompareText(Link.TargetPath, AddBackslash(Root) + 'windshare.exe') = 0) and
    (Link.Arguments = '');
end;

function PublishShortcut(const Location, Kind: String): Boolean;
var
  Path, Staged: String;
  Link: Variant;
begin
  // [Icons] runs before activation can fail. Publish only after the selector
  // commits. Existing links already target the stable launcher or belong to the user.
  try
    Path := ExpandConstant(Location);
    Result := FileExists(Path);
    if Result then
    begin
      if (Existing.Ownership = owMissing) and ManagedShortcut(Path, Existing.Root, Link) then
      begin
        Link.TargetPath := ExpandConstant('{app}\windshare.exe');
        Link.WorkingDirectory := ExpandConstant('{app}');
        Link.Save;
      end;
      Exit;
    end;
    Staged := ExpandConstant('{tmp}\') + Kind + '.lnk';
    CreateShellLink(Staged, '', ExpandConstant('{app}\windshare.exe'), '',
      ExpandConstant('{app}'), '', 0, SW_SHOWNORMAL);
    Result := ForceDirectories(ExtractFileDir(Path)) and FileCopy(Staged, Path, True);
  except
    Result := False;
  end;
  if not Result then
    Trace('shortcut_failed', 'link=' + Kind);
end;

procedure PublishShortcuts;
var
  StartOK, DesktopOK: Boolean;
begin
  StartOK := PublishShortcut(StartShortcut, StartMenuLink);
  DesktopOK := not WizardIsTaskSelected('desktopicon') or PublishShortcut(DesktopShortcut, DesktopLink);
  // A redirected or unwritable desktop must not undo a usable installation.
  if not (StartOK and DesktopOK) then
    SuppressibleMsgBox(FmtMessage(CustomMessage('ShortcutFailed'), [ExpandConstant('{app}\windshare.exe')]),
      mbInformation, MB_OK, IDOK);
end;

procedure RemoveShortcut(const Location, Kind: String);
var
  Path: String;
  Link: Variant;
begin
  try
    Path := ExpandConstant(Location);
    if not FileExists(Path) then
      Exit;
    if not ManagedShortcut(Path, ExpandConstant('{app}'), Link) then
    begin
      Trace('shortcut_preserved', 'link=' + Kind + ' reason=custom_target');
      Exit;
    end;
    UnpinShellLink(Path);
    if not DeleteFile(Path) then
      Trace('shortcut_removal_failed', 'link=' + Kind + ' reason=delete_failed');
  except
    // If the shell cannot inspect a shortcut, its name alone cannot establish ownership.
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=inspection_failed');
  end;
end;

procedure RemoveShortcuts;
begin
  RemoveShortcut(DesktopShortcut, DesktopLink);
  RemoveShortcut(StartShortcut, StartMenuLink);
end;
