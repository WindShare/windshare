const
  AbsentLauncher = 'absent';

function LauncherPath: String;
begin
  Result := ExpandConstant('{app}\windshare.exe');
end;

function LauncherFile(const Name, FileName: String): String;
begin
  Result := AddBackslash(Payload(Name)) + FileName;
end;

// Missing is a valid pre-install state. Access failures and redirected files
// must never authorize replacing or deleting an unknown launcher.
function LauncherDigest(const Path, Step: String; var Failure: TFailureDetail): String;
var
  Attr, Code: DWORD;
begin
  Result := '';
  Attr := GetFileAttributesW(Path);
  if Attr = INVALID_ATTRIBUTES then
  begin
    Code := DLLGetLastError;
    if MissingPath(Code) then
      Result := AbsentLauncher
    else
      Failure := Win32Failure(Step, Code);
    Exit;
  end;
  if not ReplacedFile(Attr) then
  begin
    try
      Result := GetSHA256OfFile(Path);
    except
      Result := '';
    end;
  end;
  if Result = '' then
    Failure := FailureAt(Step);
end;

function VerifyLauncher(const Path, Expected, Step: String; var Failure: TFailureDetail): Boolean;
var
  Actual: String;
begin
  Actual := LauncherDigest(Path, Step, Failure);
  Result := (Actual <> '') and (Actual = Expected);
  if not Result and (Actual <> '') then
    Failure := FailureAt(Step);
end;

function CopyLauncher(const Source, Dest, Expected, Step: String; var Failure: TFailureDetail): Boolean;
begin
  Result := Boolean(CopyFileW(Source, Dest, True));
  if not Result then
    Failure := Win32Failure(Step, DLLGetLastError)
  else
    Result := VerifyLauncher(Dest, Expected, 'verify_' + Step, Failure);
end;

function PublishLauncher(var Failure: TFailureDetail): Boolean;
var
  Change: TPendingPublication;
  Source, Staged, Backup: String;
begin
  Result := False;
  Source := LauncherFile(Candidate, 'windshare.exe');
  Change.Original := LauncherDigest(LauncherPath, 'inspect_launcher', Failure);
  if Change.Original = '' then
    Exit;
  Change.Replacement := LauncherDigest(Source, 'inspect_candidate_launcher', Failure);
  if Change.Replacement = '' then
    Exit;
  if Change.Replacement = AbsentLauncher then
  begin
    Failure := FailureAt('missing_candidate_launcher');
    Exit;
  end;
  if Change.Original = Change.Replacement then
  begin
    Trace('launcher_unchanged', 'candidate=' + Candidate);
    Result := (Pending.Generation = Candidate) or BeginPublication(Failure);
    Exit;
  end;

  Staged := LauncherFile(Candidate, LauncherStage);
  Backup := LauncherFile(Candidate, LauncherBackup);
  if not CopyLauncher(Source, Staged, Change.Replacement, 'copy_launcher', Failure) then
    Exit;
  if (Change.Original <> AbsentLauncher) and
    not CopyLauncher(LauncherPath, Backup, Change.Original, 'backup_launcher', Failure) then
    Exit;

  // Persist both sides before the rename. A process exit cannot be recorded
  // atomically with the swap, so recovery compares the live file with both.
  Change.Generation := Candidate;
  if not WritePending(Change, Failure) then
    Exit;
  Trace('launcher_prepared', 'candidate=' + Candidate + ' original_absent=' +
    IntToStr(Ord(Change.Original = AbsentLauncher)));
  if Change.Original = AbsentLauncher then
  begin
    Result := Boolean(MoveFileExW(Staged, LauncherPath, MOVE_WRITE_THROUGH));
    if not Result then
      Failure := Win32Failure('create_launcher', DLLGetLastError);
  end
  else
    Result := ReplaceStagedFile(Staged, LauncherPath, 'replace_launcher', Failure);
end;

procedure DiscardLauncherBackup(const Change: TPendingPublication);
var
  Deferred: Boolean;
begin
  if (Change.Original = Change.Replacement) or (Change.Original = AbsentLauncher) then
    Exit;
  Deferred := False;
  RetireFile(Change.Generation, LauncherBackup, Deferred);
end;

function RollbackLauncher(const Change: TPendingPublication; var Failure: TFailureDetail): TRecovery;
var
  Live, Backup: String;
begin
  Result := rrUnchanged;
  if Change.Original = Change.Replacement then
    Exit;
  Live := LauncherDigest(LauncherPath, 'inspect_current_launcher', Failure);
  // Covers both a crash before the rename and a retry after a successful undo.
  if (Live <> '') and (Live = Change.Original) then
    Exit;
  Result := rrLauncher;
  if Live = '' then
    Exit;
  if (Live = AbsentLauncher) or (Live <> Change.Replacement) then
  begin
    Failure := FailureAt('launcher_changed');
    Exit;
  end;
  if PayloadKind(Payload(Change.Generation)) = '' then
  begin
    Failure := FailureAt('check_launcher_payload');
    Exit;
  end;

  if Change.Original = AbsentLauncher then
  begin
    if not DeleteFileW(LauncherPath) then
    begin
      Failure := Win32Failure('remove_launcher', DLLGetLastError);
      Exit;
    end;
  end
  else
  begin
    Backup := LauncherFile(Change.Generation, LauncherBackup);
    if not VerifyLauncher(Backup, Change.Original, 'verify_launcher_backup', Failure) then
      Exit;
    if not ReplaceStagedFile(Backup, LauncherPath, 'restore_launcher', Failure) then
      Exit;
  end;
  if not VerifyLauncher(LauncherPath, Change.Original, 'verify_restored_launcher', Failure) then
    Exit;
  if Change.Original = AbsentLauncher then
    Result := rrRemoved
  else
    Result := rrRestored;
end;
