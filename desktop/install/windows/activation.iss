type
  TCommitFailure = (cfNone, cfIncomplete, cfVerification, cfBusy, cfRecord, cfLauncher, cfSelector);
  TRecovery = (rrNone, rrRestored, rrRemoved, rrLauncher, rrRecord, rrShell, rrNoSelector);

var
  CommitFailure: TCommitFailure;
  Recovery: TRecovery;
  RecoveryFailure: TFailureDetail;

function RecoveryFields: String;
begin
  case Recovery of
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
  // Integration is only changed after publication. A failed switch must
  // never run a shell installer or unregister a working command.
  if OwnsDestination and (Publication in [pubRecorded, pubUnknown]) then
    Recovery := rrNoSelector
  else if not InstallLauncher(Previous, RecoveryFailure) then
    Recovery := rrLauncher
  else if (Publication = pubNever) or not OwnsDestination then
    Recovery := rrRemoved
  else
    Recovery := rrRestored;
  Trace('recovery', 'generation=' + Previous + ' recovery=' + RecoveryFields);
end;

function VerifyCandidate(var Failure: TFailureDetail): Boolean;
var
  Dir: String;
begin
  Dir := Payload(Candidate);
  Result := ApplicationFilesPresent(Dir);
  if not Result then
  begin
    Failure := FailureAt('check_payload');
    Trace('verification', 'reason=missing_payload');
    Exit;
  end;
  Result := RunChecked('host_check', Dir + '\windshare-probe.exe', '--host-check', Dir, Failure);
  if Result then
    Trace('verification', 'candidate=' + Candidate + ' child_exit=0')
  else
    Trace('verification', 'candidate=' + Candidate + FailureFields(Failure, ''));
end;

function CommitCandidate(var Failure: TFailureDetail): TCommitFailure;
begin
  Result := cfVerification;
  if not VerifyCandidate(Failure) then
    Exit;
  // Sharing may have started during extraction. Never interrupt a running share.
  Result := cfBusy;
  if not WaitForInstallation('', True) then
    Exit;
  Result := cfRecord;
  if not RecordPublication(PublicationInProgress) then
    Exit;
  Result := cfLauncher;
  if not InstallLauncher(Candidate, Failure) then
    Exit;
  Result := cfSelector;
  if not WriteSelector(Candidate, ActiveFile, Failure) then
  begin
    RestoreLauncher;
    Exit;
  end;
  Result := cfNone;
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
    rrNone: if (Publication = pubSelected) and (PreviousHealth = phPresent) then
      Result := Result + #13#10 + CustomMessage('PreviousUnchanged');
    rrRestored: Result := Result + #13#10 + CustomMessage('PreviousRestored');
    rrLauncher: Result := Result + #13#10 + CustomMessage('LauncherRecoveryFailed');
    rrShell: Result := Result + #13#10 + CustomMessage('ShellRecoveryFailed');
    rrRecord, rrNoSelector: Result := Result + #13#10 + CustomMessage('RecoveryFailed');
  end;
end;
