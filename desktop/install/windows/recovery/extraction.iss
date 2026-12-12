const
  AttemptKey = 'Software\' + IdentityName + '.Setup';
  AttemptValue = 'FirstInstall';
  PartialValue = 'PartialFile';
  UninstallerName = 'unins000.exe';
  UninstallLog = 'unins000.dat';

var
  ExtractingDir: String;

function AttemptIdentity(const Root, Name: String): String;
begin
  // One value binds a generation to a canonical path even if Setup dies mid-write.
  Result := Name + '|' + DesktopAppId + '|' + InstallChannel + '|' + Root;
end;

procedure ForgetFirstInstall;
begin
  if RegValueExists(HKCU, AttemptKey, AttemptValue) and not RegDeleteKeyIncludingSubkeys(HKCU, AttemptKey) then
    Trace('attempt_retained', 'reason=delete_failed');
end;

function SetupRoot: String;
begin
  Result := RemoveBackslashUnlessRoot(ExpandFileName(ExpandConstant('{app}')));
end;

function BeginFirstInstall: Boolean;
var
  Root: String;
begin
  Root := SetupRoot;
  Result := RegWriteStringValue(HKCU, AttemptKey, AttemptValue, AttemptIdentity(Root, Candidate));
  if Result then
  begin
    ExtractingDir := Root;
    Trace('attempt_started', 'candidate=' + Candidate);
  end;
end;

// Unlike generation files, a generic name such as LICENSE is no evidence of
// ownership. Only remove unchanged copies left by this exact extraction.
function ExtractedFileReceipt(const Path, Name: String): String;
var
  Entry: TFindRec;
begin
  Result := '';
  if not FindFirst(Path, Entry) then
    Exit;
  try
    if ReplacedFile(Entry.Attributes) then
      Exit;
    if (ExtractFileName(Path) <> UninstallLog) and (ExtractFileName(Path) <> UninstallerName) and
      (Pos('\versions\' + Name + '\', Path) = 0) then
    begin
      Result := Name + '|' + GetSHA256OfFile(Path);
      Exit;
    end;
    // Avoid reading the entire payload a second time during a normal install.
    Result := Name + '|' + IntToStr(Entry.SizeHigh) + ':' + IntToStr(Entry.SizeLow) + ':' +
      IntToStr(Entry.CreationTime.dwHighDateTime) + ':' + IntToStr(Entry.CreationTime.dwLowDateTime) + ':' +
      IntToStr(Entry.LastWriteTime.dwHighDateTime) + ':' + IntToStr(Entry.LastWriteTime.dwLowDateTime);
  finally
    FindClose(Entry);
  end;
end;

procedure RememberFile(const Path: String);
var
  Receipt: String;
begin
  try
    Receipt := ExtractedFileReceipt(Path, Candidate);
    if (Receipt <> '') and RegWriteStringValue(HKCU, AttemptKey, Path, Receipt) then
      Exit;
  except
    // Missing evidence disables automatic cleanup, never a healthy installation.
  end;
  Trace('attempt_file_untracked', 'candidate=' + Candidate + ' file=' + ExtractFileName(Path));
end;

procedure BeginExtractFile;
begin
  if Existing.Ownership <> owUnregistered then
    Exit;
  ExtractingDir := ExtractFileDir(ExpandConstant(CurrentFileName));
  if ExtractFileName(CurrentFileName) = ReceiptFile then
  begin
    // By the first [Files] entry Inno has finished its own executable.
    RememberFile(AddBackslash(ExtractingDir) + UninstallerName);
    RememberFile(AddBackslash(ExtractingDir) + UninstallLog);
  end;
end;

procedure EndExtractFile;
begin
  ExtractingDir := '';
  if Existing.Ownership = owUnregistered then
    RememberFile(ExpandConstant(CurrentFileName));
end;

function PartialReceipt(const Name, Path: String; const Entry: TFindRec): String;
begin
  Result := Name + '|' + Path + '|' + IntToStr(Entry.CreationTime.dwHighDateTime) + ':' +
    IntToStr(Entry.CreationTime.dwLowDateTime);
end;

procedure CurInstallProgressChanged(CurProgress, MaxProgress: Integer);
var
  Entry: TFindRec;
  Path, Receipt: String;
begin
  // Inno writes a randomly named file before renaming it to the destination.
  // Never infer ownership from an is-*.tmp pattern during recovery.
  if (ExtractingDir = '') or not FindFirst(AddBackslash(ExtractingDir) + 'is-*.tmp', Entry) then
    Exit;
  try
    Path := AddBackslash(ExtractingDir) + Entry.Name;
    Receipt := PartialReceipt(Candidate, Path, Entry);
    if not ReplacedFile(Entry.Attributes) and HasSharingViolation(Path) and not FindNext(Entry) then
    begin
      // The log already exists while Inno is extracting the uninstaller.
      if (ExtractingDir = SetupRoot) and not FileExists(AddBackslash(ExtractingDir) + UninstallerName) then
        RememberFile(AddBackslash(ExtractingDir) + UninstallLog);
      ExtractingDir := '';
      if not RegWriteStringValue(HKCU, AttemptKey, PartialValue, Receipt) then
        Trace('attempt_file_untracked', 'candidate=' + Candidate + ' reason=partial_write_failed');
    end;
  finally
    FindClose(Entry);
  end;
end;
