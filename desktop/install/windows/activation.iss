type
  TCommitFailure = (cfNone, cfIncomplete, cfVerification, cfBusy, cfPending, cfRecord, cfLauncher, cfSelector);
  TRecoveryCause = (rcInterruption, rcPublishFailure);
  TRecovery = (rrNone, rrRestored, rrRemoved, rrShell, rrLauncher, rrBoth, rrNoSelector);

var
  CommitFailure: TCommitFailure;
  Recovery: TRecovery;

function RecoveryName: String;
begin
  case Recovery of
    rrRestored: Result := 'restored';
    rrRemoved: Result := 'removed';
    rrShell: Result := 'shell_failed';
    rrLauncher: Result := 'launcher_failed';
    rrBoth: Result := 'shell_and_launcher_failed';
    rrNoSelector: Result := 'no_valid_selector';
  else
    Result := 'not_needed';
  end;
end;

function RecoveryIncomplete: Boolean;
begin
  Result := Recovery in [rrShell, rrLauncher, rrBoth, rrNoSelector];
end;

procedure ClearPending;
var
  Failure: String;
begin
  if not DeleteInstalledFile(PendingFile, Failure) then
    Trace('pending_retained', 'reason=' + Failure + ' recovery=retry_on_next_setup');
end;

procedure RestorePrevious(Cause: TRecoveryCause);
var
  ShellOK, LauncherOK: Boolean;
begin
  // Integration runs only after publication. A failed launcher/selector swap
  // leaves the previous provider untouched, even if it cannot be registered again.
  if OwnsDestination and (Publication in [pubRecorded, pubUnknown]) then
    Recovery := rrNoSelector
  else
  begin
    ShellOK := (Cause = rcPublishFailure) or ApplyIntegration(IntegratedGeneration);
    LauncherOK := InstallLauncher(Previous);
    if not ShellOK and not LauncherOK then
      Recovery := rrBoth
    else if not ShellOK then
      Recovery := rrShell
    else if not LauncherOK then
      Recovery := rrLauncher
    else if (Publication = pubNever) or not OwnsDestination then
      Recovery := rrRemoved
    else
      Recovery := rrRestored;
  end;
  Trace('recovery', 'generation=' + Previous + ' recovery=' + RecoveryName);
  if not RecoveryIncomplete then
    ClearPending;
end;

function VerifyCandidate: Boolean;
var
  Dir: String;
  Code: Integer;
begin
  Dir := Payload(Candidate);
  Result := ApplicationFilesPresent(Dir);
  if not Result then
  begin
    Trace('verification', 'reason=missing_payload');
    Exit;
  end;
  Result := Exec(Dir + '\windshare-launcher.exe', '--host-check', Dir, SW_HIDE, ewWaitUntilTerminated, Code)
    and (Code = 0);
  Trace('verification', 'candidate=' + Candidate + ' code=' + IntToStr(Code));
end;

function CommitCandidate: TCommitFailure;
begin
  Result := cfVerification;
  if not VerifyCandidate then
    Exit;
  // Sharing may have started during extraction. Never interrupt a running share.
  Result := cfBusy;
  if not WaitForInstallation('', True) then
    Exit;
  Result := cfPending;
  if not WriteSelector(Candidate, PendingFile) then
    Exit;
  Result := cfRecord;
  if not RecordPublication(PublicationInProgress) then
  begin
    ClearPending;
    Exit;
  end;
  if not InstallLauncher(Candidate) then
    Result := cfLauncher
  else if not WriteSelector(Candidate, ActiveFile) then
    Result := cfSelector
  else
  begin
    RecordPublication(Candidate);
    Trace('committed', 'previous=' + Previous + ' active=' + Candidate);
    Result := cfNone;
    Exit;
  end;
  RestorePrevious(rcPublishFailure);
end;

function CommitReason: String;
begin
  case CommitFailure of
    cfVerification: Result := 'verification_failed';
    cfBusy: Result := 'files_busy';
    cfPending: Result := 'pending_write_failed';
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
    rrNone: if Publication = pubSelected then
      Result := Result + #13#10 + CustomMessage('PreviousUnchanged');
    rrRestored: Result := Result + #13#10 + CustomMessage('PreviousRestored');
    rrLauncher: Result := Result + #13#10 + CustomMessage('LauncherRecoveryFailed');
    rrShell: Result := Result + #13#10 + CustomMessage('ShellRecoveryFailed');
    rrBoth, rrNoSelector: Result := Result + #13#10 + CustomMessage('RecoveryFailed');
  end;
end;
