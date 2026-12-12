const
  StartMenuLink = 'start_menu';
  DesktopLink = 'desktop';

function PublishShortcut(const Location, Kind: String): Boolean;
var
  Path, Staged: String;
begin
  // [Icons] runs before activation can fail. Publish only after the selector
  // commits. Existing links already target the stable launcher or belong to the user.
  try
    Path := ExpandConstant(Location);
    Result := FileExists(Path);
    if Result then
      Exit;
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
  Shell, Link: Variant;
begin
  try
    Path := ExpandConstant(Location);
    if not FileExists(Path) or ((GetFileAttributesW(Path) and REPARSE_POINT) <> 0) then
      Exit;
    // Uninstall must leave a replacement or a custom command with the same name alone.
    Shell := CreateOleObject('WScript.Shell');
    Link := Shell.CreateShortcut(Path);
    if (CompareText(Link.TargetPath, ExpandConstant('{app}\windshare.exe')) <> 0) or
      (Link.Arguments <> '') then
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
