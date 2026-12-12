type
  TCommitFailure = (cfNone, cfIncomplete, cfVerification, cfBusy, cfPending, cfShell, cfLauncher, cfSelector);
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
begin
  if FileExists(PendingFile) and not DeleteFile(PendingFile) then
    Trace('pending_retained', 'reason=delete_failed');
end;

procedure RestorePrevious;
var
  ShellOK, LauncherOK: Boolean;
begin
  // The selector, never a pending intent or a directory listing, authorizes
  // running a previous generation's registration code.
  if Installation = isDamaged then
    Recovery := rrNoSelector
  else
  begin
    ShellOK := ApplyIntegration(Previous);
    LauncherOK := InstallLauncher(Previous);
    if not ShellOK and not LauncherOK then
      Recovery := rrBoth
    else if not ShellOK then
      Recovery := rrShell
    else if not LauncherOK then
      Recovery := rrLauncher
    else if Installation = isNew then
      Recovery := rrRemoved
    else
      Recovery := rrRestored;
  end;
  Trace('recovery', 'generation=' + Previous + ' recovery=' + RecoveryName);
  if not RecoveryIncomplete then
    ClearPending;
end;

procedure VerifyCandidate;
var
  Dir: String;
  Code: Integer;
begin
  Dir := Payload(Candidate);
  Verified := FileExists(Dir + '\windshare.exe') and FileExists(Dir + '\windshare_host.dll') and
    FileExists(Dir + '\windshare_shell.dll') and FileExists(Dir + '\windshare.ico');
  if not Verified then
  begin
    Trace('verification', 'reason=missing_payload');
    Exit;
  end;
  Verified := Exec(Dir + '\windshare-launcher.exe', '--host-check', Dir, SW_HIDE, ewWaitUntilTerminated, Code)
    and (Code = 0);
  Trace('verification', 'candidate=' + Candidate + ' code=' + IntToStr(Code));
end;

function IsVerified: Boolean;
begin
  Result := Verified;
end;

function CommitCandidate: TCommitFailure;
begin
  Result := cfVerification;
  if not Verified then
    Exit;
  // Sharing may have started during extraction. Never interrupt a running share.
  Result := cfBusy;
  if not WaitForInstallation('', True) then
    Exit;
  Result := cfPending;
  if not WriteSelector(Candidate, PendingFile) then
    Exit;
  if not ApplyIntegration(Candidate) then
    Result := cfShell
  else if not InstallLauncher(Candidate) then
    Result := cfLauncher
  else if not WriteSelector(Candidate, ActiveFile) then
    Result := cfSelector
  else
  begin
    ClearPending;
    Trace('committed', 'previous=' + Previous + ' active=' + Candidate);
    Result := cfNone;
    Exit;
  end;
  RestorePrevious;
end;

function CommitReason: String;
begin
  case CommitFailure of
    cfVerification: Result := 'verification_failed';
    cfBusy: Result := 'files_busy';
    cfPending: Result := 'pending_write_failed';
    cfShell: Result := 'registration_failed';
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
    cfShell: Result := CustomMessage('CannotRegister');
  else
    Result := CustomMessage('PublishFailed');
  end;
  case Recovery of
    rrNone: if Installation = isPublished then
      Result := Result + #13#10 + CustomMessage('PreviousUnchanged');
    rrRestored: Result := Result + #13#10 + CustomMessage('PreviousRestored');
    rrLauncher: Result := Result + #13#10 + CustomMessage('LauncherRecoveryFailed');
    rrShell: Result := Result + #13#10 + CustomMessage('ShellRecoveryFailed');
    rrBoth, rrNoSelector: Result := Result + #13#10 + CustomMessage('RecoveryFailed');
  end;
end;
