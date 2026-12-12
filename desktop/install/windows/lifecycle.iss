const
  SelectedTasks = 'Inno Setup: Selected Tasks';
  DeselectedTasks = 'Inno Setup: Deselected Tasks';

  // Inno owns its native failures. These codes apply only after file extraction.
  ExitActivationFailed = 20;
  ExitRecoveryFailed = 21;

type
  TSetupPhase = (spPreparing, spExtracting, spActivating, spPublished);

var
  PreviousSelected, PreviousDeselected: String;
  Phase: TSetupPhase;

function InitializeSetup: Boolean;
begin
  BeginOperation('install');
  Result := True;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Rejection: String;
begin
  RequestedMode := EffectiveIntegrationMode;
  Existing := InspectDirectory;
  Result := DestinationError(ExpandConstant('{app}'), Existing);
  if Result <> '' then
  begin
    ReportFailure('prepare', 'destination_rejected', 'not_needed');
    Exit;
  end;
#ifdef SparsePackage
  if WizardIsTaskSelected(ContextMenuTask) and (not IsWindows11OrNewer) then
  begin
    ReportFailure('prepare', 'unsupported_windows', 'not_needed');
    Result := CustomMessage('NeedsWindows11');
    Exit;
  end;
#endif
  if not InspectInstallation then
  begin
    ReportFailure('prepare', 'unsafe_destination', 'not_needed');
    Result := CustomMessage('InstallRecordError');
    Exit;
  end;
  Rejection := SetupRejection;
  if Rejection <> '' then
  begin
    ReportFailure('prepare', Rejection, 'not_needed');
    if Rejection = 'downgrade' then
      Result := CustomMessage('Downgrade')
    else
      Result := CustomMessage('VersionUnknown');
    Exit;
  end;
  if (Existing.Ownership = owMissing) and not ReplacementRequested and
    (SuppressibleMsgBox(FmtMessage(CustomMessage('ConfirmReplacement'), [Existing.Root]),
      mbConfirmation, MB_YESNO or MB_DEFBUTTON2, IDNO) <> IDYES) then
  begin
    Result := FmtMessage(CustomMessage('LocationMissing'), [Existing.Root]);
    Exit;
  end;
  if not WaitForInstallation(CustomMessage('CloseToInstall'), WizardSilent()) then
  begin
    ReportFailure('prepare', 'files_busy', 'not_needed');
    Result := CustomMessage('CloseToInstall');
    Exit;
  end;
  Recovery := rrNone;
  // An interrupted update may have left a broken launcher. A verified fresh
  // candidate can repair it even when the previous files cannot be restored.
  if FileExists(PendingFile) then
    RestorePrevious(rcInterruption);
  if Existing.Ownership <> owUnregistered then
  begin
    RegQueryStringValue(HKCU, UninstallKey, SelectedTasks, PreviousSelected);
    RegQueryStringValue(HKCU, UninstallKey, DeselectedTasks, PreviousDeselected);
  end;
  Candidate := NewGeneration(RequestedMode);
  Trace('prepared', OperationContext + ' candidate=' + Candidate);
end;

function GetCustomSetupExitCode: Integer;
begin
  if CommitFailure = cfNone then
    Result := 0
  else if RecoveryIncomplete then
    Result := ExitRecoveryFailed
  else
    Result := ExitActivationFailed;
end;

function CanLaunch: Boolean;
begin
  Result := CommitFailure = cfNone;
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
  Trace('preference_save_failed', 'generation=' + Candidate + ' task=' + ContextMenuTask);
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssInstall then
  begin
    if not ForceDirectories(Versions) or not PlainDirectory(Versions) or
      not CreateDir(Payload(Candidate)) or
      not SaveStringToFile(Payload(Candidate) + '\.windshare', DesktopAppId + ':' + PackageMode, False) then
    begin
      ReportFailure('prepare', 'create_payload_failed', RecoveryName);
      SuppressibleMsgBox(CustomMessage('PrepareFailed'), mbError, MB_OK, IDOK);
      Abort;
    end;
    Phase := spExtracting;
  end
  else if CurStep = ssPostInstall then
  begin
    // Inno has finalized its own transaction. Never report success if activation aborts.
    Phase := spActivating;
    CommitFailure := cfIncomplete;
    CommitFailure := CommitCandidate;
    if CommitFailure <> cfNone then
    begin
      ReportFailure('activation', CommitReason, RecoveryName);
      // Inno has already advertised this build. A failed first install has
      // an uninstaller for cleanup, but no version that can block a retry.
      RecordPublication(PublicationHistory);
      RecordIntegration;
      RegWriteStringValue(HKCU, UninstallKey, 'DisplayVersion', PreviousDisplayVersion);
      if Existing.Ownership <> owUnregistered then
      begin
        RegWriteStringValue(HKCU, UninstallKey, SelectedTasks, PreviousSelected);
        RegWriteStringValue(HKCU, UninstallKey, DeselectedTasks, PreviousDeselected);
      end;
      SuppressibleMsgBox(CommitMessage, mbError, MB_OK, IDOK);
    end
    else
    begin
      Phase := spPublished;
      PublishIntegration;
      ClearPending;
      PublishShortcuts;
      PreserveContextMenuOptOut;
      if IntegrationOutcome <> ioRecoveryFailed then
        Sweep(Candidate, IntegratedGeneration);
    end;
  end;
end;

procedure DeinitializeSetup;
begin
  // A completed publication must survive a subsequent failure to read the selector.
  if Phase = spExtracting then
    ReportFailure('extract', 'extraction_incomplete', RecoveryName);
  if (Phase = spExtracting) or ((Phase = spActivating) and not FileExists(PendingFile)) then
  begin
    Retire(Candidate);
    RemoveDir(Versions);
  end;
end;

function InitializeUninstall: Boolean;
begin
  BeginOperation('uninstall');
  Existing := InspectDirectory;
  Result := OwnsDestination and InspectInstallation;
  if not Result then
  begin
    ReportFailure('prepare', 'ownership_unverified', 'not_needed');
    SuppressibleMsgBox(CustomMessage('InstallRecordError'), mbError, MB_OK, IDOK);
    Exit;
  end;
  Trace('prepared', OperationContext + ' mode=' + GenerationMode(Previous));
  Result := WaitForInstallation(CustomMessage('CloseToRemove'), UninstallSilent());
  if not Result then
    ReportFailure('prepare', 'files_busy', 'not_needed');
end;

procedure RecordRemovalFailed(const Path, Failure: String);
begin
  ReportFailure('remove_state', Failure + ' file=' + ExtractFileName(Path), 'check_access_and_retry_uninstall');
  SuppressibleMsgBox(CustomMessage('CannotRemoveState'), mbError, MB_OK, IDOK);
  Abort;
end;

procedure RemoveInstallRecord(const Path: String);
var
  Failure: String;
begin
  if not DeleteInstalledFile(Path, Failure) then
    RecordRemovalFailed(Path, Failure);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  Failure: String;
begin
  if CurUninstallStep = usUninstall then
  begin
    if not CanDeleteInstalledFile(PendingFile, Failure) then
      RecordRemovalFailed(PendingFile, Failure);
    if not CanDeleteInstalledFile(ActiveFile, Failure) then
      RecordRemovalFailed(ActiveFile, Failure);
    if not UnregisterSparsePackageForUninstall or not RemoveClassic then
    begin
      ReportFailure('unregister', 'registration_removal_failed', 'not_needed');
      SuppressibleMsgBox(CustomMessage('CannotUnregister'), mbError, MB_OK, IDOK);
      Abort;
    end;
    // Keep the active selector and the uninstaller usable if the first removal fails.
    RemoveInstallRecord(PendingFile);
    RemoveInstallRecord(ActiveFile);
    RemoveShortcuts;
    Sweep('', '');
  end
  else if CurUninstallStep = usDone then
    Trace('removed', OperationContext);
end;
