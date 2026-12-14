type
  TCommitFailure = (cfNone, cfIncomplete, cfVerification, cfBusy, cfRecord, cfLauncher, cfSelector);

var
  CommitFailure: TCommitFailure;
  Recovery: TRecovery;
  RecoveryFailure: TFailureDetail;

function RecoveryFields: String;
begin
  case Recovery of
    rrUnchanged: Result := 'unchanged';
    rrRestored: Result := 'restored';
    rrRemoved: Result := 'removed';
    rrLauncher: Result := 'launcher_failed';
    rrShell: Result := 'shell_failed';
    rrRecord: Result := 'record_failed';
    rrNoSelector: Result := 'no_valid_selector';
  else
    Result := 'not_needed';
  end;
  if Recovery in [rrLauncher, rrRecord, rrShell] then
    Result := Result + FailureFields(RecoveryFailure, 'recovery_');
end;

function RecoveryIncomplete: Boolean;
begin
  Result := Recovery in [rrLauncher, rrRecord, rrShell, rrNoSelector];
end;

procedure RestoreLauncher;
begin
  Recovery := RollbackLauncher(Pending, RecoveryFailure);
  if (Recovery <> rrLauncher) and OwnsDestination and (Publication in [pubRecorded, pubUnknown]) then
    Recovery := rrNoSelector;
  Trace('recovery', 'generation=' + Previous + ' candidate=' + Pending.CandidateGeneration +
    ' backup=' + Pending.Rollback.BackupGeneration + ' recovery=' + RecoveryFields);
end;

function CanRetireFailedCandidate: Boolean;
var
  Failure: TFailureDetail;
begin
  Result := (Pending.CandidateGeneration <> Candidate) or not FileExists(PendingFile);
  // A pending selector alone does not pin another full payload on every retry.
  // Keep the candidate on an ambiguous commit or while it holds a needed backup.
  if Result or not (CommitFailure in [cfRecord, cfLauncher, cfSelector]) or
    (Pending.Rollback.BackupGeneration = Candidate) then
    Exit;
  Result := (Pending.Repair.BackupGeneration <> Candidate) or
    VerifyLauncher(LauncherPath, Pending.Repair.Original, 'check_repair_undo', Failure);
end;

function VerifyCandidate(var Failure: TFailureDetail): Boolean;
var
  Dir, Probe: String;
begin
  Dir := Payload(Candidate);
  // Only the candidate needs a probe. An installed runtime can serve shares without it.
  Probe := Dir + '\windshare-probe.exe';
  Result := RuntimeFilesPresent(Dir) and FileExists(Probe);
  if not Result then
  begin
    Failure := FailureAt('check_payload');
    Trace('verification', 'reason=missing_payload');
    Exit;
  end;
  Result := RunChecked('host_check', Probe, '--host-check', Dir, Failure);
  if Result then
    Trace('verification', 'candidate=' + Candidate + ' child_exit=0')
  else
    Trace('verification', 'candidate=' + Candidate + FailureFields(Failure, ''));
end;

function SwitchRuntime(var Failure: TFailureDetail): TCommitFailure;
var
  Temp: String;
begin
  Result := cfSelector;
  if not StageSelector(Candidate, Temp, Failure) then
    Exit;
  // Only the rename can publish the runtime. Invalidate the old history at
  // that boundary in case the new selector is lost before we can record it.
  if not RecordPublication(PublicationInProgress) then
  begin
    DeleteFile(Temp);
    Result := cfRecord;
    Exit;
  end;
  if ReplaceSelector(Temp, ActiveFile, Failure) then
    Result := cfNone;
end;

function CommitCandidate(var Failure: TFailureDetail): TCommitFailure;
begin
  // Inno rebuilt the uninstall key. Without a live selector, recovery needs
  // the previous generation to corroborate the journal even during the probe.
  if Publication = pubRecorded then
  begin
    Result := cfRecord;
    if not RecordPublication(BeforeInstall.History) then
      Exit;
    Trace('publication_history_preserved', 'generation=' + BeforeInstall.History);
  end;
  Result := cfVerification;
  if not VerifyCandidate(Failure) then
    Exit;
  // Sharing may have started during extraction. Never interrupt a running share.
  Result := cfBusy;
  if not WaitForInstallation('', True) then
    Exit;
  Result := cfLauncher;
  if not PublishLauncher(Failure) then
    Exit;
  Result := SwitchRuntime(Failure);
  if Result = cfNone then
    DiscardLauncherBackups
  else
    RestoreLauncher;
end;

function CommitReason: String;
begin
  case CommitFailure of
    cfVerification: Result := 'verification_failed';
    cfBusy: Result := 'files_busy';
    cfRecord: Result := 'publication_record_failed';
    cfLauncher: Result := 'launcher_replace_failed';
    cfSelector: Result := 'selector_replace_failed';
  else
    Result := 'incomplete';
  end;
end;

function CommitMessage: String;
begin
  case CommitFailure of
    cfVerification: Result := CustomMessage('VerifyFailed');
    cfBusy: Result := CustomMessage('CloseToInstall');
  else
    Result := CustomMessage('PublishFailed');
  end;
  case Recovery of
    rrNone, rrUnchanged: if (Publication = pubSelected) and (PreviousHealth = phPresent) then
      Result := Result + #13#10 + CustomMessage('PreviousUnchanged');
    rrRestored: Result := Result + #13#10 + CustomMessage('PreviousRestored');
    rrLauncher: Result := Result + #13#10 + CustomMessage('LauncherRecoveryFailed');
    rrShell: Result := Result + #13#10 + CustomMessage('ShellRecoveryFailed');
    rrRecord, rrNoSelector: Result := Result + #13#10 + CustomMessage('RecoveryFailed');
  end;
end;
