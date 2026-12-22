const
  ERROR_ALREADY_EXISTS_CODE = 183;
  // Inno owns its native failures. These codes apply only after file extraction.
  ExitActivationFailed = 20;
  ExitRecoveryFailed = 21;

type
  TSetupPhase = (spPreparing, spExtracting, spActivating, spPublished);

var
  Phase: TSetupPhase;

function CreateMutexW(Attributes: LongInt; InitialOwner: BOOL; Name: String): LongInt;
  external 'CreateMutexW@kernel32.dll stdcall';

function BeginMaintenance(const Action: String; Silent: Boolean): Boolean;
var
  Handle: LongInt;
  Code: DWORD;
  MutexName: String;
begin
  BeginOperation(Action);
  // Setup and Uninstall share HKCU across sessions, even when the destination
  // changes. The channel AppId and the user's profile stay fixed across repairs.
  MutexName := 'Global\WindShare-Maintenance-' + DesktopAppId + '-' +
    GetSHA256OfUnicodeString(Lowercase(ExpandConstant('{localappdata}')));
  Result := False;
  repeat
    Handle := CreateMutexW(0, False, MutexName);
    Code := DLLGetLastError;
    if Handle = 0 then
    begin
      ReportFailure('prepare', 'maintenance_unavailable win32=' + IntToStr(Code), 'retry');
      if not Silent then
        SuppressibleMsgBox(CustomMessage('MaintenanceUnavailable'), mbError, MB_OK, IDOK);
      Exit;
    end;
    if Code <> ERROR_ALREADY_EXISTS_CODE then
    begin
      // Keep the non-inheritable handle until process exit. Native rollback and
      // uninstaller cleanup can outlive the final script callback.
      Trace('maintenance_acquired', 'app_id=' + DesktopAppId);
      Result := True;
      Exit;
    end;
    CloseHandle(Handle);
    Trace('maintenance_busy', 'app_id=' + DesktopAppId);
    if Silent then
      Break;
    // Uninstall has already loaded its own removal log. A concurrent upgrade
    // can replace it, so only Setup may retry in this process.
    if IsUninstaller then
    begin
      SuppressibleMsgBox(CustomMessage('MaintenanceBusy'), mbError, MB_OK, IDOK);
      Break;
    end;
  until SuppressibleMsgBox(CustomMessage('MaintenanceBusy'), mbError, MB_RETRYCANCEL, IDCANCEL) <> IDRETRY;
  ReportFailure('prepare', 'maintenance_busy', 'retry_after_completion');
end;

function InitializeSetup: Boolean;
begin
  Result := BeginMaintenance('setup', WizardSilent());
  if not Result then
    Exit;
  Result := RecoverSetupRecord;
  if not Result then
  begin
    ReportFailure('prepare', 'record_recovery_failed', 'record_failed');
    SuppressibleMsgBox(CustomMessage('RecoveryFailed'), mbError, MB_OK, IDOK);
  end;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Rejection: String;
begin
  // A retry can select a different destination. Only a verified version
  // comparison can classify this attempt as a repair or an upgrade.
  OperationAction := 'setup';
  InstalledVersion := 'unknown';
  IntegrationAction := PlanIntegration;
  Existing := InspectDirectory;
  Result := DestinationError(ExpandConstant('{app}'), Existing);
  if Result <> '' then
  begin
    ReportFailure('prepare', 'destination_rejected ownership=' + OwnershipName(Existing.Ownership), 'check_destination');
    Exit;
  end;
  if not InspectInstallation then
  begin
    ReportFailure('prepare', 'unsafe_destination', 'not_needed');
    Result := CustomMessage('InstallRecordError');
    Exit;
  end;
  Rejection := PlanSetup;
  if Rejection <> '' then
  begin
    ReportFailure('prepare', Rejection, 'not_needed');
    if Rejection = 'downgrade' then
      Result := CustomMessage('Downgrade')
    else
      Result := CustomMessage('VersionUnknown');
    Exit;
  end;
  if not ConfirmLocationRecovery(ExpandConstant('{app}'), Existing) then
  begin
    Trace('recovery_declined', 'ownership=' + OwnershipName(Existing.Ownership));
    Result := CustomMessage('RecoveryDeclined');
    Exit;
  end;
  if not WaitForInstallation(CustomMessage('CloseToInstall'), WizardSilent()) then
  begin
    ReportFailure('prepare', 'files_busy', 'not_needed');
    Result := CustomMessage('CloseToInstall');
    Exit;
  end;
  if not PrepareDestination(SetupRoot) then
  begin
    ReportFailure('prepare', 'attempt_cleanup_failed', 'check_access_and_retry');
    Result := CustomMessage('PrepareFailed');
    Exit;
  end;
  InspectIntegration;
  Recovery := rrNone;
  // An interrupted update may have left a broken launcher. A verified fresh
  // candidate can repair it even when the previous files cannot be restored.
  if OwnsDestination and FileExists(PendingFile) then
  begin
    case Interruption of
      ipStaged: Recovery := rrUnchanged;
      ipLauncherPrepared: RestoreLauncher;
      ipAfterSwitch:
        begin
          DiscardLauncherBackups;
          if (Publication = pubSelected) and not RecoverInterruptedIntegration(RecoveryFailure) then
          begin
            Recovery := rrShell;
            Trace('recovery', 'generation=' + Previous + ' recovery=' + RecoveryFields);
          end;
        end;
    end;
    if not RecoveryIncomplete then
      ClearPending;
  end;
  CaptureSetupRecord;
  Candidate := NewGeneration(RequestedMode);
  Trace('prepared', OperationContext + ' candidate=' + Candidate);
end;

function GetCustomSetupExitCode: Integer;
begin
  if Phase = spPublished then
    Result := 0
  else if RecoveryIncomplete then
    Result := ExitRecoveryFailed
  else
    Result := ExitActivationFailed;
end;

function CanLaunch: Boolean;
begin
  Result := Phase = spPublished;
end;

procedure PreserveContextMenuOptOut;
var
  Tasks: String;
begin
  // Inno omits hidden tasks from both lists. Keep an earlier opt-out across
  // emulated upgrades without turning a missing capability into a new opt-out.
  if (IntegrationAction <> iaUnavailable) or (Pos(',' + ContextMenuTask + ',', ',' + BeforeInstall.Deselected + ',') = 0) then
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

procedure CompletePublication;
var
  Recorded, ShortcutsOK: Boolean;
  Outcome: String;
begin
  // Once the selector changes, failure of an optional operation must never
  // retire the active payload or disable the launch action.
  Phase := spPublished;
  Trace('committed', 'previous=' + Previous + ' active=' + Candidate);
  Recorded := RecordPublication(Candidate);
  if Recorded then
    RecordPayload(Candidate);
  PreserveContextMenuOptOut;
  PublishIntegration;
  ShortcutsOK := PublishShortcuts;
  if Recorded and (IntegrationOutcome <> ioRecoveryFailed) then
  begin
    ClearPending;
    if Provider.Source <> psUnknown then
      ForEachOtherGeneration(Candidate, Provider.Generation, @Retire);
  end;
  NotifyPreservedGenerations(WizardSilent());
  FirewallOutcome := ConfigureFirewall({#FirewallSilent}, WizardIsTaskSelected(FirewallTask));
  if GenerationsPreserved or not Recorded or not ShortcutsOK or (FirewallOutcome in [foPartial, foFailed]) or
    (IntegrationOutcome in [ioRestored, ioFailed, ioRecoveryFailed]) then
    Outcome := 'partial'
  else
    Outcome := 'success';
  Trace('completed', OperationContext + ' active=' + Candidate + ' outcome=' + Outcome + ' exit=0');
end;

procedure AbortPreparation(const Reason, RecoveryHint, Message: String);
begin
  ReportFailure('prepare', Reason, RecoveryHint);
  SuppressibleMsgBox(Message, mbError, MB_OK, IDOK);
  Abort;
end;

procedure RecreateRoot(const Root: String);
var
  Identity, Context: String;
  Failure: TFailureDetail;
begin
  Context := ' candidate=' + Candidate;
  if not StageRebuildRoot(Root, Identity, Failure) then
    AbortPreparation('rebuild_failed' + Context + FailureFields(Failure, ''), 'check_destination',
      CustomMessage('PrepareFailed'));
  // Once renamed, neither path is safe to delete on failed verification.
  // A later retry can still match the witness if this lookup was interrupted.
  case VerifyRebuildRoot(Root, Identity, Failure) of
    rcMatch: TrackExtraction;
    rcUnavailable:
      AbortPreparation('identity_unavailable' + Context + FailureFields(Failure, ''), 'check_access_and_retry',
        FmtMessage(CustomMessage('RebuildUnavailable'), [Root]));
  else
    AbortPreparation('identity_mismatch' + Context + FailureFields(Failure, ''), 'check_destination',
      FmtMessage(CustomMessage('RebuildMismatch'), [Root]));
  end;
end;

function PrepareVersions: Boolean;
begin
  if IsInPlaceRecovery(ExpandConstant('{app}'), Existing) then
  begin
    RecreateRoot(Existing.Root);
    Result := CreateDir(Versions);
    if Result then
      Trace('location_recreated', 'ownership=' + OwnershipName(Existing.Ownership));
  end
  else
    Result := ForceDirectories(Versions);
end;

procedure CurStepChanged(CurStep: TSetupStep);
var
  Failure: TFailureDetail;
begin
  if CurStep = ssInstall then
  begin
    if (Existing.Ownership = owUnregistered) and not BeginFirstInstall then
      AbortPreparation('attempt_write_failed', 'check_registry_access', CustomMessage('PrepareFailed'));
    if not PrepareVersions or not PlainDirectory(Versions) or
      not CreateDir(Payload(Candidate)) or
      not SaveStringToFile(AddBackslash(Payload(Candidate)) + PayloadMarker, DesktopAppId + ':' + PackageMode, False) then
      AbortPreparation('create_payload_failed', RecoveryFields, CustomMessage('PrepareFailed'));
    // A failed undo still owns the journal. Its setup snapshot remains valid
    // until a verified repair is ready to publish, even across another crash.
    if (Recovery <> rrLauncher) and not BeginPublication(Failure) then
    begin
      // A failed write can leave a truncated snapshot that a future attempt
      // cannot verify. The freshly marked payload is still ours to retire.
      Retire(Candidate);
      RemoveDir(Versions);
      AbortPreparation('pending_write_failed' + FailureFields(Failure, ''), RecoveryFields, CustomMessage('PrepareFailed'));
    end;
    Phase := spExtracting;
  end
  else if CurStep = ssPostInstall then
  begin
    // Inno has finalized its own transaction. Never report success if activation aborts.
    Phase := spActivating;
    ForgetAttempt;
    CommitFailure := cfIncomplete;
    CommitFailure := CommitCandidate(Failure);
    if CommitFailure = cfNone then
      CompletePublication
    else
    begin
      if not RestoreSetupRecord(BeforeInstall) then
      begin
        Recovery := rrRecord;
        RecoveryFailure := FailureAt('restore_record');
      end;
      if not RecoveryIncomplete then
        ClearPending;
      ReportFailure('activation', CommitReason + FailureFields(Failure, ''), RecoveryFields);
      SuppressibleMsgBox(CommitMessage, mbError, MB_OK, IDOK);
    end;
  end;
end;

procedure DeinitializeSetup;
begin
  if Phase = spExtracting then
    ReportFailure('extract', 'extraction_incomplete', RecoveryFields);
  // Tracking can start during preparation. A failed directory identity
  // check or a second wizard never acquired this attempt.
  if ExtractionStage <> esInactive then
  begin
    RollbackAttempt(SetupRoot);
    Exit;
  end;
  if (Phase = spExtracting) and not RecoveryIncomplete then
    ClearPending;
  // A completed publication must survive a subsequent failure to read the selector.
  if (Phase = spExtracting) or ((Phase = spActivating) and CanRetireFailedCandidate) then
  begin
    Retire(Candidate);
    RemoveDir(Versions);
  end;
end;

function InitializeUninstall: Boolean;
begin
  Result := BeginMaintenance('uninstall', UninstallSilent());
  if not Result then
    Exit;
  Existing := InspectDirectory;
  Result := OwnsDestination and InspectInstallation;
  if not Result then
  begin
    ReportFailure('prepare', 'ownership_unverified ownership=' + OwnershipName(Existing.Ownership), 'check_installation');
    SuppressibleMsgBox(OwnershipProblem(Existing), mbError, MB_OK, IDOK);
    Exit;
  end;
  Trace('prepared', OperationContext + ' mode=' + GenerationMode(Previous));
  Result := WaitForInstallation(CustomMessage('CloseToRemove'), UninstallSilent());
  if not Result then
    ReportFailure('prepare', 'files_busy', 'not_needed');
end;

procedure CheckRemovalAccess(const Paths: TArrayOfString);
var
  I: Integer;
  Failure: String;
begin
  for I := 0 to GetArrayLength(Paths) - 1 do
    if not CanDeleteInstalledFile(Paths[I], Failure) then
      RecordRemovalFailed(Paths[I], Failure);
end;

procedure RemoveRecords(const Paths: TArrayOfString);
var
  I: Integer;
  Failure: String;
begin
  for I := 0 to GetArrayLength(Paths) - 1 do
    if not DeleteInstalledFile(Paths[I], Failure) then
      RecordRemovalFailed(Paths[I], Failure);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  EntryPoints, OwnershipRecords: TArrayOfString;
  RemovalFailure: TFailureDetail;
begin
  if CurUninstallStep = usUninstall then
  begin
    EntryPoints := [PendingFile, IntegrationFile, ExpandConstant('{app}\windshare.exe')];
    OwnershipRecords := [ActiveFile, AddBackslash(Existing.Root) + ReceiptFile];
    CheckRemovalAccess(EntryPoints);
    CheckRemovalAccess(OwnershipRecords);
    ForEachOtherGeneration(Previous, '', @CheckRetirementAccess);
    if not UnregisterSparsePackageForUninstall(RemovalFailure) or not RemoveClassic(RemovalFailure) then
    begin
      ReportFailure('unregister', 'registration_removal_failed' + FailureFields(RemovalFailure, ''), 'not_needed');
      SuppressibleMsgBox(CustomMessage('CannotUnregister'), mbError, MB_OK, IDOK);
      Abort;
    end;
    // A blocked retirement must leave a retryable installation. With a damaged
    // desktop.id, only the selected generation can corroborate ownership.
    ForEachOtherGeneration(Previous, '', @Retire);
    OfferFirewallRemoval({#FirewallUninstallSilent});
    RemoveRecords(EntryPoints);
    if Previous <> '' then
      Retire(Previous);
    RemoveDir(Versions);
    RemoveRecords(OwnershipRecords);
    ForgetAttempt;
    RemoveShortcuts;
  end
  else if CurUninstallStep = usPostUninstall then
    NotifyPreservedGenerations(UninstallSilent())
  else if CurUninstallStep = usDone then
    Trace('removed', OperationContext);
end;
