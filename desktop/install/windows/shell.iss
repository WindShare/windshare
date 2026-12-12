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

function RemoveClassic: Boolean;
begin
  Result := RemoveKey(VerbPath) and RemoveKey(ClassPath);
end;

function HasShellLibrary(const Dir: String): Boolean;
var
  Attr: DWORD;
begin
  Attr := GetFileAttributesW(AddBackslash(Dir) + ShellLibrary);
  Result := (Attr <> INVALID_ATTRIBUTES) and not ReplacedFile(Attr);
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

function RegisterClassic(const Dir: String): Boolean;
begin
  // Publish the verb last so a new registration never points at an incomplete server.
  Result := HasShellLibrary(Dir) and
    RegWriteStringValue(HKCU, ClassPath, '', 'WindShare Explorer Command') and
    RegWriteStringValue(HKCU, ServerPath, 'ThreadingModel', 'Apartment') and
    RegWriteStringValue(HKCU, ServerPath, '', AddBackslash(Dir) + ShellLibrary) and
    RegWriteStringValue(HKCU, VerbPath, 'MultiSelectModel', 'Player') and
    RegWriteStringValue(HKCU, VerbPath, 'ExplorerCommandHandler', CommandId);
end;

function RunPackageCommand(const Params: String): Boolean;
var
  Code: Integer;
begin
  Result := Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    '-NoProfile -NonInteractive ' + Params, '', SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  if not Result then
    Trace('package_failed', 'code=' + IntToStr(Code));
end;

function RemoveSparse: Boolean;
begin
  Result := not HasInstalledSparsePackage(IdentityName) or RunPackageCommand(
    '-Command "$ErrorActionPreference = ''Stop''; Get-AppxPackage -Name ''' + IdentityName +
    ''' | Remove-AppxPackage"');
end;

function RegisterSparse(const Dir: String): Boolean;
begin
  Result := RunPackageCommand('-ExecutionPolicy Bypass -File "' + Dir +
    '\register-identity.ps1" -InstallDir "' + Dir + '"');
end;

function RemoveIntegration: Boolean;
var
  SparseRemoved: Boolean;
begin
  // Either registration can survive an interrupted switch between packages.
  SparseRemoved := RemoveSparse;
  Result := RemoveClassic and SparseRemoved;
end;

function RegisterIntegration(const Name: String): Boolean;
var
  Mode: String;
begin
  Mode := GenerationMode(Name);
  Trace('integration', 'generation=' + Name + ' mode=' + Mode);
  if Mode = 'classic' then
    Result := RegisterClassic(Payload(Name)) and RemoveSparse
  else if (Mode = 'manifest') or (Mode = 'msix') then
    Result := RegisterSparse(Payload(Name)) and RemoveClassic
  else
    Result := False;
end;

function UnregisterSparsePackageForUninstall: Boolean;
var
  Answer: Integer;
begin
  Result := True;
  while not RemoveSparse do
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
