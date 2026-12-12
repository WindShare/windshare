const
  StartMenuLink = 'start_menu';
  DesktopLink = 'desktop';
  // Inno replaces its uninstall key on every upgrade, including failed activations.
  ShortcutKey = 'Software\' + IdentityName + '.Shortcuts';

function ManagedShortcut(const Path, Kind: String): Boolean;
var
  Receipt: String;
begin
  Result := False;
  if ((GetFileAttributesW(Path) and REPARSE_POINT) <> 0) or
    not RegQueryStringValue(HKCU, ShortcutKey, Kind, Receipt) then
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=unmanaged')
  else if GetSHA256OfFile(Path) <> Receipt then
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=modified')
  else
    Result := True;
end;

function PublishShortcut(const Location, Kind: String): Boolean;
var
  Path, Staged, Digest: String;
  LinkExists: Boolean;
begin
  // Publish only after the selector commits. A deliberate move off a missing
  // drive is the only reason to replace an existing stable launcher link.
  try
    Path := ExpandConstant(Location);
    LinkExists := FileExists(Path);
    if LinkExists and ((Existing.Ownership <> owMissing) or not ManagedShortcut(Path, Kind)) then
    begin
      Result := True;
      Exit;
    end;
    Staged := ExpandConstant('{tmp}\') + Kind + '.lnk';
    CreateShellLink(Staged, '', ExpandConstant('{app}\windshare.exe'), '',
      ExpandConstant('{app}'), '', 0, SW_SHOWNORMAL);
    // Hash the staged copy so we never claim a user's replacement as our own.
    Digest := GetSHA256OfFile(Staged);
    Result := ForceDirectories(ExtractFileDir(Path)) and FileCopy(Staged, Path, not LinkExists);
    if Result and not RegWriteStringValue(HKCU, ShortcutKey, Kind, Digest) then
      Trace('shortcut_untracked', 'link=' + Kind + ' reason=receipt_write_failed recovery=remove_manually');
  except
    Result := False;
  end;
  if not Result then
    Trace('shortcut_failed', 'link=' + Kind);
end;

function PublishShortcuts: Boolean;
var
  StartOK, DesktopOK: Boolean;
begin
  StartOK := PublishShortcut(StartShortcut, StartMenuLink);
  DesktopOK := not WizardIsTaskSelected('desktopicon') or PublishShortcut(DesktopShortcut, DesktopLink);
  // A redirected or unwritable desktop must not undo a usable installation.
  Result := StartOK and DesktopOK;
  if not Result then
    SuppressibleMsgBox(FmtMessage(CustomMessage('ShortcutFailed'), [ExpandConstant('{app}\windshare.exe')]),
      mbInformation, MB_OK, IDOK);
end;

procedure RemoveShortcut(const Location, Kind: String);
var
  Path, Failure: String;
begin
  try
    Path := ExpandConstant(Location);
    if FileExists(Path) and ManagedShortcut(Path, Kind) then
    begin
      UnpinShellLink(Path);
      if not DeleteInstalledFile(Path, Failure) then
        Trace('shortcut_removal_failed', 'link=' + Kind + ' reason=' + Failure + ' recovery=remove_manually');
    end;
  except
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=inspection_failed recovery=review_manually');
  end;
  if RegValueExists(HKCU, ShortcutKey, Kind) and not RegDeleteValue(HKCU, ShortcutKey, Kind) then
    Trace('shortcut_receipt_retained', 'link=' + Kind + ' reason=delete_failed recovery=check_registry_access');
end;

procedure RemoveShortcuts;
begin
  RemoveShortcut(DesktopShortcut, DesktopLink);
  RemoveShortcut(StartShortcut, StartMenuLink);
  RegDeleteKeyIfEmpty(HKCU, ShortcutKey);
end;
