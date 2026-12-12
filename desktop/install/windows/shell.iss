const
  ContextMenuTask = 'contextmenu';
  CommandId = '{{#ShellClass}}';
  ClassPath = '{#ShellClasses}\CLSID\{{#ShellClass}}';
  VerbPath = '{#ShellClasses}\AllFilesystemObjects\shell\{#ShellVerb}';
  ServerPath = ClassPath + '\InprocServer32';
  WINDOWS_11_MIN_MAJOR = 10;
  WINDOWS_11_MIN_BUILD = 22000;

function NativeWindowsArchitecture: String;
begin
  case {#NativeProcessor} of
    paX64: Result := 'x64';
    paArm64: Result := 'arm64';
  else
    Result := 'unknown';
  end;
end;

function IsWindows11OrNewer: Boolean;
var
  WinVer: TWindowsVersion;
begin
  GetWindowsVersionEx(WinVer);
  Result := (WinVer.Major > WINDOWS_11_MIN_MAJOR) or
    ((WinVer.Major = WINDOWS_11_MIN_MAJOR) and (WinVer.Build >= WINDOWS_11_MIN_BUILD));
end;

function CanOfferContextMenu: Boolean;
begin
  // Classic loads inside native Explorer. Sparse packages use a COM surrogate.
  if PackageMode = 'classic' then
    Result := NativeWindowsArchitecture = ShellArchitecture
  else
    Result := IsWindows11OrNewer;
end;

function PlanIntegration: TIntegrationAction;
begin
  if not CanOfferContextMenu then
  begin
    Result := iaUnavailable;
    if PackageMode = 'classic' then
      Trace('integration_skipped', 'mode=classic reason=architecture_mismatch shell=' + ShellArchitecture + ' os=' + NativeWindowsArchitecture)
    else
      Trace('integration_skipped', 'mode=' + PackageMode + ' reason=unsupported_windows');
  end
  else if WizardIsTaskSelected(ContextMenuTask) then
    Result := iaRegister
  else
    Result := iaRemove;
end;

function HasInstalledSparsePackage(const PackageName: String): Boolean;
var
  Subkeys: TArrayOfString;
  Prefix: String;
  I: Integer;
begin
  Result := False;
  Prefix := Lowercase(PackageName + '_');
  if not RegGetSubkeyNames(
    HKEY_CURRENT_USER,
    'Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages',
    Subkeys
  ) then
    Exit;
  for I := 0 to GetArrayLength(Subkeys) - 1 do
  begin
    if Pos(Prefix, Lowercase(Subkeys[I])) = 1 then
    begin
      Result := True;
      Exit;
    end;
  end;
end;

function RemoveKey(const Key: String): Boolean;
begin
  Result := not RegKeyExists(HKCU, Key) or RegDeleteKeyIncludingSubkeys(HKCU, Key);
end;

function RemoveClassic(var Failure: TFailureDetail): Boolean;
begin
  Result := RemoveKey(VerbPath) and RemoveKey(ClassPath);
  if not Result then
    Failure := FailureAt('remove_classic');
end;

function CheckShellLibrary(const Dir: String; var Failure: TFailureDetail): Boolean;
var
  Attr: DWORD;
begin
  Attr := GetFileAttributesW(AddBackslash(Dir) + ShellLibrary);
  Result := (Attr <> INVALID_ATTRIBUTES) and not ReplacedFile(Attr);
  if Attr = INVALID_ATTRIBUTES then
    Failure := Win32Failure('check_shell_library', DLLGetLastError)
  else if not Result then
    Failure := FailureAt('check_shell_library');
end;

function VerifyCandidateCommand(var Failure: TFailureDetail): Boolean;
var
  Dir: String;
begin
  // Only new providers need to prove they can serve the installer's CLSID.
  // Discovery and recovery must not execute a historical payload's probe.
  Dir := Payload(Candidate);
  Result := CheckShellLibrary(Dir, Failure) and
    RunChecked('shell_check', Dir + '\windshare-probe.exe', '--shell-check {#ShellClass}', Dir, Failure);
  if Result then
    Trace('shell_verified', 'generation=' + Candidate + ' mode=' + PackageMode);
end;

function HasShellLibrary(const Dir: String): Boolean;
var
  Ignored: TFailureDetail;
begin
  Result := CheckShellLibrary(Dir, Ignored);
end;

function RegisteredClassicGeneration: String;
var
  Handler, Server, CandidateName: String;
begin
  // Registry data can identify a provider, never an arbitrary DLL or a
  // package registration script. Rebuild the path under the owned root.
  Result := '';
  if not RegQueryStringValue(HKCU, VerbPath, 'ExplorerCommandHandler', Handler) or
    (CompareText(Handler, CommandId) <> 0) or not RegQueryStringValue(HKCU, ServerPath, '', Server) then
    Exit;
  CandidateName := ExtractFileName(ExtractFileDir(Server));
  if ValidGeneration(CandidateName) and (GenerationMode(CandidateName) = 'classic') and
    (CompareText(Server, AddBackslash(Payload(CandidateName)) + ShellLibrary) = 0) and
    (PayloadKind(Payload(CandidateName)) = 'classic') and HasShellLibrary(Payload(CandidateName)) then
    Result := CandidateName;
end;

function RegisterClassic(const Dir: String; var Failure: TFailureDetail): Boolean;
begin
  Result := False;
  if not CheckShellLibrary(Dir, Failure) then
    Exit;
  // Publish the verb last so a new registration never points at an incomplete server.
  if not RegWriteStringValue(HKCU, ClassPath, '', 'WindShare Explorer Command') then
    Failure := FailureAt('write_class')
  else if not RegWriteStringValue(HKCU, ServerPath, 'ThreadingModel', 'Apartment') or
    not RegWriteStringValue(HKCU, ServerPath, '', AddBackslash(Dir) + ShellLibrary) then
    Failure := FailureAt('write_server')
  else if not RegWriteStringValue(HKCU, VerbPath, 'MultiSelectModel', 'Player') or
    not RegWriteStringValue(HKCU, VerbPath, 'ExplorerCommandHandler', CommandId) then
    Failure := FailureAt('write_verb')
  else
    Result := True;
end;

function RunPackageCommand(const Step, Params: String; var Failure: TFailureDetail): Boolean;
begin
  Result := RunChecked(Step, ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    '-NoProfile -NonInteractive ' + Params, '', Failure);
  if not Result then
    Trace('package_failed', 'command=powershell' + FailureFields(Failure, ''));
end;

function RemoveSparse(var Failure: TFailureDetail): Boolean;
begin
  Result := not HasInstalledSparsePackage(IdentityName) or RunPackageCommand('remove_package',
    '-Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''' + IdentityName +
    ''' | Remove-AppxPackage"', Failure);
end;

function RegisterSparse(const Dir: String; var Failure: TFailureDetail): Boolean;
begin
  Result := RunPackageCommand('register_package', '-ExecutionPolicy Bypass -File "' + Dir +
    '\register-identity.ps1" -InstallDir "' + Dir + '"', Failure);
end;

function RemoveIntegration(var Failure: TFailureDetail): Boolean;
var
  ClassicFailure: TFailureDetail;
begin
  // Attempt both removals even if the first fails, preserving the first error.
  Result := RemoveSparse(Failure);
  if not RemoveClassic(ClassicFailure) then
  begin
    if Result then
      Failure := ClassicFailure
    else
      Trace('integration_removal_failed', 'mode=classic' + FailureFields(ClassicFailure, ''));
    Result := False;
  end;
end;

function RegisterIntegration(const Name: String; var Failure: TFailureDetail): Boolean;
var
  Mode: String;
begin
  Mode := GenerationMode(Name);
  Trace('integration', 'generation=' + Name + ' mode=' + Mode);
  if Mode = 'classic' then
    Result := RegisterClassic(Payload(Name), Failure) and RemoveSparse(Failure)
  else if (Mode = 'manifest') or (Mode = 'msix') then
    Result := RegisterSparse(Payload(Name), Failure) and RemoveClassic(Failure)
  else
  begin
    Failure := FailureAt('check_provider_mode');
    Result := False;
  end;
end;

function UnregisterSparsePackageForUninstall(var Failure: TFailureDetail): Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while not RemoveSparse(Failure) do
  begin
    if UninstallSilent then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      CustomMessage('CannotUnregister') + #13#10#13#10 + CustomMessage('RemoveAnyway'),
      mbError, MB_ABORTRETRYIGNORE, IDABORT);
    if Answer = IDRETRY then
      Continue;
    if Answer = IDIGNORE then
    begin
      Trace('shell_removal_skipped', 'reason=user_choice');
      Exit;
    end;
    Result := False;
    Exit;
  end;
end;
