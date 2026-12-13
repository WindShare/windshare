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

function SetFileAttributesW(Path: String; Attributes: DWORD): BOOL;
  external 'SetFileAttributesW@kernel32.dll stdcall';

function BackupLauncher(const Expected: String; var Failure: TFailureDetail): Boolean;
var
  Backup: String;
  Attr: DWORD;
begin
  Result := Expected = AbsentLauncher;
  if Result then
    Exit;
  Backup := LauncherFile(Candidate, LauncherBackup);
  Result := CopyLauncher(LauncherPath, Backup, Expected, 'backup_launcher', Failure);
  if not Result then
    Exit;
  // CopyFileW inherits the read-only bit that can block the swap itself.
  // Only the new private copy must remain removable after a failed attempt.
  Attr := GetFileAttributesW(Backup);
  if (Attr <> INVALID_ATTRIBUTES) and not ReplacedFile(Attr) and ((Attr and FILE_ATTRIBUTE_READONLY) <> 0) then
  begin
    Result := Boolean(SetFileAttributesW(Backup, Attr and not FILE_ATTRIBUTE_READONLY));
    if not Result then
      Failure := Win32Failure('prepare_launcher_backup', DLLGetLastError);
  end;
end;

function PrepareLauncher(const Change: TLauncherChange; var Failure: TFailureDetail): Boolean;
var
  Next: TPendingPublication;
begin
  Next := Pending;
  Next.CandidateGeneration := Candidate;
  if Change.Original = Change.Replacement then
  begin
    // The selector can still commit a new generation. Preserve the outstanding
    // undo while making that switch recognizable on restart.
    Result := (Pending.CandidateGeneration = Candidate) or WritePending(Next, Failure);
    Exit;
  end;

  if Next.Rollback.BackupGeneration = '' then
    Next.Rollback := Change
  else
  begin
    // If even the last repair could not be undone, collapse only a verified
    // sequence of our own replacements. Never adopt an unrelated live edit.
    if (Next.Repair.Original = Next.Rollback.Replacement) and (Next.Repair.Replacement = Change.Original) then
      Next.Rollback.Replacement := Change.Original;
    Next.Repair := Change;
  end;
  Result := WritePending(Next, Failure);
end;

function PublishLauncher(var Failure: TFailureDetail): Boolean;
var
  Change: TLauncherChange;
  Source, Staged: String;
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
    Result := PrepareLauncher(Change, Failure);
    Exit;
  end;

  Staged := LauncherFile(Candidate, LauncherStage);
  if not CopyLauncher(Source, Staged, Change.Replacement, 'copy_launcher', Failure) or
    not BackupLauncher(Change.Original, Failure) then
    Exit;

  // Persist both sides before the rename. A process exit cannot be recorded
  // atomically with the swap, so recovery compares the live file with both.
  Change.BackupGeneration := Candidate;
  if not PrepareLauncher(Change, Failure) then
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

procedure DiscardLauncherBackup(const Change: TLauncherChange);
var
  Deferred: Boolean;
begin
  if (Change.BackupGeneration = '') or (Change.Original = AbsentLauncher) or
    (PayloadKind(Payload(Change.BackupGeneration)) = '') then
    Exit;
  Deferred := False;
  RetireFile(Change.BackupGeneration, LauncherBackup, Deferred);
end;

procedure DiscardLauncherBackups;
begin
  DiscardLauncherBackup(Pending.Repair);
  DiscardLauncherBackup(Pending.Rollback);
end;

function UndoLauncherChange(const Change: TLauncherChange; const Live: String; var Failure: TFailureDetail): TRecovery;
var
  Backup: String;
begin
  Result := rrUnchanged;
  // Covers both a crash before the rename and a retry after a successful undo.
  if Live = Change.Original then
    Exit;
  Result := rrLauncher;
  if Live = '' then
    Exit;
  if (Live = AbsentLauncher) or (Live <> Change.Replacement) then
  begin
    Failure := FailureAt('launcher_changed');
    Exit;
  end;
  if PayloadKind(Payload(Change.BackupGeneration)) = '' then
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
    Backup := LauncherFile(Change.BackupGeneration, LauncherBackup);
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

function RollbackLauncher(const Journal: TPendingPublication; var Failure: TFailureDetail): TRecovery;
var
  Live: String;
begin
  Result := rrUnchanged;
  if Journal.Rollback.BackupGeneration = '' then
    Exit;
  Live := LauncherDigest(LauncherPath, 'inspect_current_launcher', Failure);
  if Live = Journal.Rollback.Original then
    Exit;

  // Restoring the file displaced by a repair does not settle the earlier
  // rollback. Both operations can be interrupted and replayed independently.
  if (Journal.Repair.BackupGeneration <> '') and (Live = Journal.Repair.Replacement) then
  begin
    Result := UndoLauncherChange(Journal.Repair, Live, Failure);
    Trace('repair_rollback', 'candidate=' + Journal.CandidateGeneration +
      ' backup=' + Journal.Repair.BackupGeneration + ' failed=' + IntToStr(Ord(Result = rrLauncher)));
    if Result = rrLauncher then
      Exit;
    Live := Journal.Repair.Original;
  end;
  Result := UndoLauncherChange(Journal.Rollback, Live, Failure);
end;
