const
  AttemptKey = 'Software\' + IdentityName + '.Setup';
  AttemptValue = 'FirstInstall';
  RebuildValue = 'WindShareRebuild';
  PartialValue = 'PartialFile';
  UninstallerName = 'unins000.exe';
  UninstallLog = 'unins000.dat';

type
  TExtractionStage = (esInactive, esUninstaller, esFiles);

var
  ExtractionStage: TExtractionStage;
  ExtractingDir, UninstallerPath: String;

function AttemptIdentity(const Root, Name: String): String;
begin
  // One value binds a generation to a canonical path even if Setup dies mid-write.
  Result := Name + '|' + DesktopAppId + '|' + InstallChannel + '|' + Root;
end;

procedure ForgetAttempt;
begin
  ExtractionStage := esInactive;
  if RegValueExists(HKCU, UninstallKey, RebuildValue) and not RegDeleteValue(HKCU, UninstallKey, RebuildValue) then
    Trace('attempt_retained', 'reason=rebuild_delete_failed');
  if RegKeyExists(HKCU, AttemptKey) and not RegDeleteKeyIncludingSubkeys(HKCU, AttemptKey) then
    Trace('attempt_retained', 'reason=delete_failed');
end;

function SetupRoot: String;
begin
  Result := RemoveBackslashUnlessRoot(ExpandFileName(ExpandConstant('{app}')));
end;

procedure TrackExtraction;
begin
  ExtractionStage := esUninstaller;
  ExtractingDir := SetupRoot;
  UninstallerPath := AddBackslash(ExtractingDir) + UninstallerName;
  Trace('attempt_started', 'candidate=' + Candidate + ' ownership=' + OwnershipName(Existing.Ownership));
end;

function BeginFirstInstall: Boolean;
begin
  Result := RegWriteStringValue(HKCU, AttemptKey, AttemptValue, AttemptIdentity(SetupRoot, Candidate));
  if Result then
    TrackExtraction;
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

procedure RememberUninstaller;
begin
  RememberFile(UninstallerPath);
  RememberFile(AddBackslash(SetupRoot) + UninstallLog);
  ExtractionStage := esFiles;
  ExtractingDir := '';
end;

function PrepareUninstallRegistration: Boolean;
begin
  // Inno finalizes the signed uninstaller's detached messages after [Files],
  // just before evaluating CreateUninstallRegKey. Bind the exact bytes to
  // this attempt without making registration depend on cleanup evidence.
  if ExtractionStage = esFiles then
    RememberFile(ChangeFileExt(UninstallerPath, '.msg'));
  Result := True;
end;

procedure BeginExtractFile;
begin
  if ExtractionStage = esInactive then
    Exit;
  // A final progress notification may be skipped on a fast extraction.
  if ExtractionStage = esUninstaller then
    RememberUninstaller;
  ExtractingDir := ExtractFileDir(ExpandConstant(CurrentFileName));
end;

procedure EndExtractFile;
begin
  ExtractingDir := '';
  if ExtractionStage = esFiles then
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
  // The uninstaller reaches its final name before the first [Files] callback.
  // Record it at the first opportunity, before an exit can orphan unins000.
  if (ExtractionStage = esUninstaller) and FileExists(UninstallerPath) then
    RememberUninstaller;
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
      if ExtractionStage = esUninstaller then
        RememberFile(AddBackslash(ExtractingDir) + UninstallLog);
      ExtractingDir := '';
      if not RegWriteStringValue(HKCU, AttemptKey, PartialValue, Receipt) then
        Trace('attempt_file_untracked', 'candidate=' + Candidate + ' reason=partial_write_failed');
    end;
  finally
    FindClose(Entry);
  end;
end;
