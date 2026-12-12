const
  APPMODEL_ERROR_NO_PACKAGE = 15700;
  DesktopTask = 'desktopicon';
  DesktopLink = 'desktop';
  StartMenuLink = 'start_menu';
  AlternateLink = 'start_menu_alternate';
  // Inno replaces its uninstall key on every upgrade, including failed activations.
  ShortcutKey = 'Software\' + IdentityName + '.Shortcuts';

type
  TDesktopDefault = (ddPending, ddAbsent, ddPresent, ddExplicit);
  TShortcutIntent = (siPreserve, siCreate, siRemove);
  TShortcutResult = (srDone, srOccupied, srFailed);
  TShortcutIdentity = (siUnpackaged, siPackaged, siUnknown);

var
  DesktopDefault: TDesktopDefault;
  ShortcutIdentity: TShortcutIdentity;

function DesktopTaskSpecified: Boolean;
var
  Merged, Inf: String;
begin
  // A full task list also expresses an opt-out by omission. Let Inno apply
  // explicit choices, including unattended installs and saved answer files.
  Inf := ExpandConstant('{param:LOADINF|}');
  Merged := ',' + Lowercase(ExpandConstant('{param:MERGETASKS|}')) + ',';
  StringChangeEx(Merged, ' ', '', True);
  Result := (ExpandConstant('{param:TASKS|$}') <> '$') or
    ((Inf <> '') and IniKeyExists('Setup', 'Tasks', ExpandFileName(Inf))) or
    (Pos(',' + DesktopTask + ',', Merged) > 0) or
    (Pos(',!' + DesktopTask + ',', Merged) > 0) or
    (Pos(',*' + DesktopTask + ',', Merged) > 0);
end;

function DesktopIconPresent: Boolean;
begin
  try
    Result := FileExists(ExpandConstant(DesktopShortcut));
  except
    // An unavailable redirected desktop must not block the options page.
    Trace('shortcut_preserved', 'link=' + DesktopLink + ' reason=desktop_unavailable');
    Result := False;
  end;
end;

procedure InitializeDesktopTask;
begin
  // Returning from the location picker must not reset a choice already made.
  if DesktopDefault <> ddPending then
    Exit;
  if DesktopTaskSpecified then
    DesktopDefault := ddExplicit
  else if DesktopIconPresent then
  begin
    DesktopDefault := ddPresent;
    WizardSelectTasks(DesktopTask);
  end
  else
  begin
    DesktopDefault := ddAbsent;
    WizardSelectTasks('!' + DesktopTask);
  end;
end;

function DesktopIntent: TShortcutIntent;
begin
  Result := siPreserve;
  if WizardIsTaskSelected(DesktopTask) then
  begin
    if DesktopDefault in [ddAbsent, ddExplicit] then
      Result := siCreate;
  end
  else if DesktopDefault in [ddPresent, ddExplicit] then
    Result := siRemove;
end;

function ManagedShortcut(const Path, Kind: String): Boolean;
var
  Receipt: String;
begin
  Result := False;
  if ReplacedFile(GetFileAttributesW(Path)) or
    not RegQueryStringValue(HKCU, ShortcutKey, Kind, Receipt) then
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=unmanaged')
  else if GetSHA256OfFile(Path) <> Receipt then
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=modified')
  else
    Result := True;
end;

procedure ForgetShortcut(const Kind: String);
begin
  if RegValueExists(HKCU, ShortcutKey, Kind) and not RegDeleteValue(HKCU, ShortcutKey, Kind) then
    Trace('shortcut_receipt_retained', 'link=' + Kind + ' reason=delete_failed recovery=check_registry_access');
end;

function ResolveShortcutIdentity: TShortcutIdentity;
var
  Failure: TFailureDetail;
begin
  Result := siUnpackaged;
  if PackagedAppUserModelId = '' then
    Exit;
  if IntegrationOutcome = ioEnabled then
    Result := siPackaged
  else if IntegrationOutcome in [ioRestored, ioRecoveryFailed] then
  begin
    // A retained Sparse registration can still match the new launcher.
    // Never run the old provider's probe or infer a match from its name.
    Result := siUnknown;
    if RunChecked('shortcut_identity', Payload(Candidate) + '\windshare-probe.exe',
      '--shortcut-identity "' + PackagedAppUserModelId + '"', ExpandConstant('{app}'), Failure) then
      Result := siPackaged
    else if (Failure.Source = csChildExit) and (Failure.Code = APPMODEL_ERROR_NO_PACKAGE) then
      Result := siUnpackaged
    else
      Trace('shortcut_identity_unknown', 'generation=' + Candidate + FailureFields(Failure, '') +
        ' recovery=preserve_matching_launcher');
  end;
end;

function ShortcutAppUserModelId: String;
begin
  // New or relocated links still need a usable target if the probe fails.
  if ShortcutIdentity = siPackaged then
    Result := PackagedAppUserModelId
  else
    Result := IdentityName;
end;

function MatchesTaskbarIdentity(const Path: String): Boolean;
var
  Shell, Folder, Item, Id: Variant;
begin
  Shell := CreateOleObject('Shell.Application');
  Folder := Shell.NameSpace(ExtractFileDir(Path));
  Item := Folder.ParseName(ExtractFileName(Path));
  Id := Item.ExtendedProperty('System.AppUserModel.ID');
  Result := not VarIsNull(Id) and not VarIsEmpty(Id) and (Id = ShortcutAppUserModelId);
end;

function TargetsLauncher(const Path: String): Boolean;
var
  Shell, Link: Variant;
  Target, Arguments: String;
begin
  // A previous failed relocation can leave a verified installation directory
  // with shortcuts still pointing at the old launcher.
  Shell := CreateOleObject('WScript.Shell');
  Link := Shell.CreateShortcut(Path);
  Target := Link.TargetPath;
  Arguments := Link.Arguments;
  Result := (CompareText(Target, ExpandConstant('{app}\windshare.exe')) = 0) and (Trim(Arguments) = '');
end;

function ReplaceShortcut(const Staged, Path, Kind: String): Boolean;
var
  Temp: String;
begin
  // A redirected Programs folder or desktop can be on another volume. Switch
  // locally so a failed copy cannot truncate the existing link.
  Temp := Path + '.' + OperationId + '.tmp';
  Result := False;
  if not FileCopy(Staged, Temp, True) then
    Exit;
  try
    Result := ManagedShortcut(Path, Kind) and Boolean(MoveFileExW(Temp, Path, MOVE_REPLACE));
  finally
    if not Result then
      DeleteFile(Temp);
  end;
end;

function WriteShortcut(const Path, Kind: String; Replace: Boolean): TShortcutResult;
var
  Staged, Digest: String;
begin
  Result := srFailed;
  Staged := ExpandConstant('{tmp}\') + ShortcutAppUserModelId + '.lnk';
  // Hash the staged copy so we never claim a user's replacement as our own.
  Digest := GetSHA256OfFile(Staged);
  if Replace then
  begin
    if not ReplaceShortcut(Staged, Path, Kind) then
      Exit;
  end
  else if not ForceDirectories(ExtractFileDir(Path)) or not FileCopy(Staged, Path, True) then
    Exit;
  if not RegWriteStringValue(HKCU, ShortcutKey, Kind, Digest) then
    Trace('shortcut_untracked', 'link=' + Kind + ' reason=receipt_write_failed recovery=remove_manually');
  Trace('shortcut_published', 'link=' + Kind);
  Result := srDone;
end;

function RemoveShortcut(const Path, Kind: String): TShortcutResult;
var
  Failure: String;
begin
  Result := srDone;
  if ManagedShortcut(Path, Kind) then
  begin
    // Removing a desktop icon must not change a user's taskbar pins.
    if IsUninstaller then
      UnpinShellLink(Path);
    if not DeleteInstalledFile(Path, Failure) then
    begin
      Trace('shortcut_removal_failed', 'link=' + Kind + ' reason=' + Failure + ' recovery=remove_manually');
      Result := srFailed;
      Exit;
    end;
    Trace('shortcut_removed', 'link=' + Kind);
  end;
  ForgetShortcut(Kind);
end;

function ReconcileShortcut(const Location, Kind: String; Intent: TShortcutIntent): TShortcutResult;
var
  Path: String;
  Attr: DWORD;
begin
  Result := srDone;
  if (Intent = siPreserve) and not RegValueExists(HKCU, ShortcutKey, Kind) then
    Exit;
  try
    Path := ExpandConstant(Location);
    Attr := GetFileAttributesW(Path);
    if Attr = INVALID_ATTRIBUTES then
    begin
      if not MissingPath(DLLGetLastError) then
        Result := srFailed
      else if Intent = siCreate then
        Result := WriteShortcut(Path, Kind, False)
      else
        ForgetShortcut(Kind);
      Exit;
    end;

    if Intent = siRemove then
      Result := RemoveShortcut(Path, Kind)
    else if ManagedShortcut(Path, Kind) then
    begin
      if not TargetsLauncher(Path) or
        ((ShortcutIdentity <> siUnknown) and not MatchesTaskbarIdentity(Path)) then
        Result := WriteShortcut(Path, Kind, True);
    end
    else if (Kind <> DesktopLink) and (ReplacedFile(Attr) or not TargetsLauncher(Path)) then
      Result := srOccupied;
  except
    Result := srFailed;
    Trace('shortcut_preserved', 'link=' + Kind + ' reason=inspection_failed recovery=review_manually');
  end;
end;

function AlternateShortcut: String;
begin
  Result := ChangeFileExt(StartShortcut, ' (2).lnk');
end;

function PublishStartMenu: Boolean;
begin
  // Only one alternate name is reserved. Never overwrite a custom command
  // or accumulate more copies on each repair.
  case ReconcileShortcut(StartShortcut, StartMenuLink, siCreate) of
    srDone: Result := not RegValueExists(HKCU, ShortcutKey, AlternateLink) or
      (ReconcileShortcut(AlternateShortcut, AlternateLink, siRemove) = srDone);
    srOccupied:
      begin
        Trace('shortcut_alternate', 'link=' + StartMenuLink + ' reason=occupied');
        Result := ReconcileShortcut(AlternateShortcut, AlternateLink, siCreate) = srDone;
      end;
  else
    Result := False;
  end;
end;

function PublishShortcuts: Boolean;
var
  StartOK, DesktopOK: Boolean;
begin
  ShortcutIdentity := ResolveShortcutIdentity;
  if ShortcutIdentity <> siUnknown then
    Trace('shortcut_identity', 'app_user_model_id=' + ShortcutAppUserModelId);
  StartOK := PublishStartMenu;
  DesktopOK := ReconcileShortcut(DesktopShortcut, DesktopLink, DesktopIntent) = srDone;
  // A redirected or unwritable desktop must not undo a usable installation.
  Result := StartOK and DesktopOK;
  if not Result then
  begin
    Trace('shortcut_failed', 'start_menu=' + IntToStr(Ord(StartOK)) + ' desktop=' + IntToStr(Ord(DesktopOK)));
    SuppressibleMsgBox(FmtMessage(CustomMessage('ShortcutFailed'), [ExpandConstant('{app}\windshare.exe')]),
      mbInformation, MB_OK, IDOK);
  end;
end;

procedure RemoveShortcuts;
begin
  ReconcileShortcut(DesktopShortcut, DesktopLink, siRemove);
  ReconcileShortcut(StartShortcut, StartMenuLink, siRemove);
  ReconcileShortcut(AlternateShortcut, AlternateLink, siRemove);
  RegDeleteKeyIfEmpty(HKCU, ShortcutKey);
end;
