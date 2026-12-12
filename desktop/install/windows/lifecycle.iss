const
  SelectedTasks = 'Inno Setup: Selected Tasks';
  DeselectedTasks = 'Inno Setup: Deselected Tasks';

var
  PreviousDisplayVersion, PreviousSelected, PreviousDeselected: String;

function ShouldSkipPage(PageID: Integer): Boolean;
begin
  // The native picker sits before the options page. Only navigate to it via
  // Change location, keeping Inno's path validation and folder browser intact.
  Result := (PageID = wpSelectDir) and
    ((WizardForm.CurPageID <> wpSelectTasks) or (InstalledDirectory <> ''));
  if (PageID = wpFinished) and PublicationFailed then
    Result := True;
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
  if WizardIsTaskSelected(ContextMenuTask) and (not IsWindows11OrNewer) then
  begin
    Result := CustomMessage('NeedsWindows11');
    Exit;
  end;
#endif
  if (DirExists(Versions) and not PlainDirectory(Versions)) or not ReadActive(Previous) then
  begin
    Result := CustomMessage('InstallRecordError');
    Exit;
  end;
  if IsDowngrade(Previous) then
  begin
    Result := CustomMessage('Downgrade');
    Log('event=desktop_install_rejected reason=downgrade installed=' + Previous + ' requested=' + PackageVersion);
    Exit;
  end;
  if not WaitForRunningAppFiles(ExpandConstant('{app}'), CustomMessage('CloseToInstall'), WizardSilent()) or
    ((Previous <> '') and not WaitForRunningAppFiles(Payload(Previous), CustomMessage('CloseToInstall'), WizardSilent())) then
  begin
    Result := CustomMessage('CloseToInstall');
    Exit;
  end;
  if FileExists(PendingFile) and not RestoreIntegration then
  begin
    Result := CustomMessage('RecoveryFailed');
    Exit;
  end;
  // Inno persists the requested choices before post-install registration can fail.
  if Previous <> '' then
  begin
    RegQueryStringValue(HKCU, UninstallKey, 'DisplayVersion', PreviousDisplayVersion);
    RegQueryStringValue(HKCU, UninstallKey, SelectedTasks, PreviousSelected);
    RegQueryStringValue(HKCU, UninstallKey, DeselectedTasks, PreviousDeselected);
  end;
  Candidate := NewGeneration(EffectiveIntegrationMode);
  Log('event=desktop_install_prepared previous=' + Previous + ' candidate=' + Candidate);
end;

procedure VerifyCandidate;
var
  Dir: String;
  Code: Integer;
begin
  Dir := Payload(Candidate);
  Verified := FileExists(Dir + '\windshare.exe') and FileExists(Dir + '\windshare_host.dll') and
    FileExists(Dir + '\windshare_shell.dll') and FileExists(Dir + '\windshare.ico') and
    Exec(Dir + '\windshare-launcher.exe', '--host-check', Dir, SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  Log('event=desktop_install_verified candidate=' + Candidate + ' code=' + IntToStr(Code) +
    ' success=' + IntToStr(Ord(Verified)));
end;

function IsVerified: Boolean;
begin
  Result := Verified;
end;

function CommitCandidate: String;
begin
  Result := CustomMessage('VerifyFailed');
  if not Verified then
    Exit;
  // Sharing may have started while Setup was extracting the candidate.
  if (Previous <> '') and HasRunningAppFiles(Payload(Previous)) then
  begin
    Result := CustomMessage('CloseToInstall');
    Exit;
  end;
  Result := CustomMessage('PublishFailed');
  if not SaveStringToFile(PendingFile, AnsiString(Candidate), False) then
    Exit;
  Result := CustomMessage('CannotRegister');
  if ApplyIntegration(Candidate) then
  begin
    Result := CustomMessage('PublishFailed');
    if InstallLauncher(Candidate) and Publish(Candidate) then
    begin
      Result := '';
      DeleteFile(PendingFile);
      Log('event=desktop_install_committed previous=' + Previous + ' active=' + Candidate);
      Exit;
    end;
  end;
  if not RestoreIntegration then
    Result := CustomMessage('RecoveryFailed');
end;

function GetCustomSetupExitCode: Integer;
begin
  Result := Ord(PublicationFailed);
end;

function CanLaunch: Boolean;
begin
  Result := not PublicationFailed;
end;

procedure PreserveContextMenuOptOut;
var
  Tasks: String;
begin
  // Inno omits hidden tasks from both lists. Keep an earlier opt-out across
  // emulated upgrades without turning a missing capability into a new opt-out.
  if CanOfferContextMenu or (Pos(',' + ContextMenuTask + ',', ',' + PreviousDeselected + ',') = 0) then
    Exit;
  if RegQueryStringValue(HKCU, UninstallKey, DeselectedTasks, Tasks) then
  begin
    if Tasks <> '' then
      Tasks := Tasks + ',';
    if RegWriteStringValue(HKCU, UninstallKey, DeselectedTasks, Tasks + ContextMenuTask) then
      Exit;
  end;
  Log('event=desktop_preference_save_failed generation=' + Candidate + ' task=' + ContextMenuTask);
end;

procedure CurStepChanged(CurStep: TSetupStep);
var
  Error: String;
begin
  if CurStep = ssInstall then
  begin
    if not ForceDirectories(Versions) or not PlainDirectory(Versions) or
      not CreateDir(Payload(Candidate)) or
      not SaveStringToFile(Payload(Candidate) + '\.windshare', DesktopAppId, False) then
    begin
      SuppressibleMsgBox(CustomMessage('PrepareFailed'), mbError, MB_OK, IDOK);
      Abort;
    end;
  end
  else if CurStep = ssPostInstall then
  begin
    // Inno has finalized its log here. Handle failures explicitly, including silent exit status.
    PublicationFailed := True;
    Error := CommitCandidate;
    PublicationFailed := Error <> '';
    if PublicationFailed then
    begin
      Log('event=desktop_install_failed previous=' + Previous + ' candidate=' + Candidate + ' reason=' + Error);
      if Previous <> '' then
      begin
        RegWriteStringValue(HKCU, UninstallKey, 'DisplayVersion', PreviousDisplayVersion);
        RegWriteStringValue(HKCU, UninstallKey, SelectedTasks, PreviousSelected);
        RegWriteStringValue(HKCU, UninstallKey, DeselectedTasks, PreviousDeselected);
      end;
      SuppressibleMsgBox(Error, mbError, MB_OK, IDOK);
    end
    else
    begin
      PreserveContextMenuOptOut;
      Sweep(Candidate);
    end;
  end;
end;

procedure DeinitializeSetup;
var
  Live: String;
begin
  if (Candidate <> '') and ReadActive(Live) and (Live <> Candidate) and not FileExists(PendingFile) then
  begin
    Retire(Candidate);
    RemoveDir(Versions);
  end;
end;

function InitializeUninstall: Boolean;
begin
  Result := ReadActive(Previous) and
    WaitForRunningAppFiles(ExpandConstant('{app}'), CustomMessage('CloseToRemove'), UninstallSilent()) and
    ((Previous = '') or WaitForRunningAppFiles(Payload(Previous), CustomMessage('CloseToRemove'), UninstallSilent()));
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
  begin
    if not UnregisterSparsePackageForUninstall or not RemoveClassic then
    begin
      SuppressibleMsgBox(CustomMessage('CannotUnregister'), mbError, MB_OK, IDOK);
      Abort;
    end;
    DeleteFile(ActiveFile);
    DeleteFile(PendingFile);
    Sweep('');
  end;
end;
