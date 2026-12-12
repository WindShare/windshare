function ShouldSkipPage(PageID: Integer): Boolean;
begin
  // The native picker sits before the options page. Only navigate to it via
  // Change location, keeping Inno's path validation and folder browser intact.
  Result := (PageID = wpSelectDir) and
    ((WizardForm.CurPageID <> wpSelectTasks) or (InstalledDirectory <> ''));
#ifdef SparsePackage
  if (PageID = wpFinished) and RegistrationFailed then
    Result := True;
#endif
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  if CurPageID = wpSelectTasks then
    ShowInstallOptions;
#ifndef SparsePackage
  if CurPageID = wpFinished then
    ShowClassicWin11ContextMenuHint;
#endif
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := DestinationError(ExpandConstant('{app}'));
  if Result <> '' then
    Exit;
#ifdef SparsePackage
  if WizardIsTaskSelected('contextmenu') and (not IsWindows11OrNewer) then
  begin
    Result := CustomMessage('NeedsWindows11');
    Exit;
  end;
#endif
  if not WaitForRunningAppFiles(ExpandConstant('{app}'), CustomMessage('CloseToInstall'), WizardSilent) then
    Result := CustomMessage('CloseToInstall');
end;

function InitializeUninstall(): Boolean;
begin
  Result := WaitForRunningAppFiles(ExpandConstant('{app}'), CustomMessage('CloseToRemove'), UninstallSilent);
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep <> ssPostInstall then
    Exit;
#ifdef SparsePackage
  // A failed transition must leave a previously working classic command intact.
  if WizardIsTaskSelected('contextmenu') then
  begin
    RegistrationFailed := not RegisterSparsePackage;
    if RegistrationFailed then
      SuppressibleMsgBox(CustomMessage('CannotRegister'), mbError, MB_OK, IDOK);
  end
  else
  begin
    RegistrationFailed := not UnregisterSparsePackage;
    if RegistrationFailed then
      SuppressibleMsgBox(CustomMessage('CannotUnregister'), mbError, MB_OK, IDOK);
  end;
  if not RegistrationFailed then
    RemoveClassicContextMenu;
#else
  RemoveStaleSparsePackageIfPresent;
  if not WizardIsTaskSelected('contextmenu') then
    RemoveClassicContextMenu;
#endif
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep <> usUninstall then
    Exit;
#ifdef SparsePackage
  if not UnregisterSparsePackageForUninstall then
    Abort;
#else
  RemoveStaleSparsePackageIfPresent;
#endif
  RemoveClassicContextMenu;
  EvacuateLockedShellDllForUninstall;
end;
