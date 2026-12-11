import {
  WINDOWS_REGISTRATION_MODES,
  identity,
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
} from '../identity.mjs';

const CANONICAL_COMMIT_PATTERN = /^[0-9a-f]{40}$/u;
const INNO_OUTPUT_BASE_SAFE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/u;

export function windowsInstallerFilename({ releaseVersion, goArch, profile, channel = 'development', registrationMode = null }) {
  if (!['amd64', 'arm64'].includes(goArch)) {
    throw new Error(`Unsupported Windows installer architecture "${goArch}"`);
  }
  if (releaseVersion) {
    releaseVersionToWindowsVersion(releaseVersion);
    return `windshare-desktop-${releaseVersion}-windows-${goArch}.exe`;
  }
  if (!['debug', 'release'].includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  const suffixParts = [goArch, profile];
  if (channel === 'development' && registrationMode === 'classic') {
    suffixParts.push('classic');
  }
  return `windshare-desktop-windows-${suffixParts.join('-')}.exe`;
}

/**
 * Resolves the Windows packaging plan from explicit environment configuration.
 *
 * Channel (`development` | `release`) and OS shell registration mode
 * (`classic` | `sparse-msix`) are orthogonal axes:
 * - Release builds require an explicit `registrationMode` so a missing signing
 *   configuration can never silently downgrade a signed release to unsigned classic.
 * - Development builds default to `sparse-msix` and also allow explicit `classic`
 *   for local and PR CI verification without touching release channel state.
 */
export function resolveWindowsPackagingPlan({
  channel = 'development',
  registrationMode = null,
  releaseVersion = null,
  releaseCommit = null,
  packageVersion = null,
  architecture = 'x64',
  signingThumbprint = null,
  publisher = null,
} = {}) {
  const trimmedMode = trimOrNull(registrationMode);
  const trimmedRelease = trimOrNull(releaseVersion);
  const trimmedCommit = trimOrNull(releaseCommit);
  const trimmedPackageVersion = trimOrNull(packageVersion);
  const trimmedThumbprint = trimOrNull(signingThumbprint);
  const trimmedPublisher = trimOrNull(publisher);

  if (!['development', 'release'].includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  if (trimmedCommit && !CANONICAL_COMMIT_PATTERN.test(trimmedCommit)) {
    throw new Error('WINDSHARE_RELEASE_COMMIT must be a 40-character lowercase hex SHA');
  }

  let resolvedMode = trimmedMode;
  if (resolvedMode !== null) {
    if (!WINDOWS_REGISTRATION_MODES.includes(resolvedMode)) {
      throw new Error(`Unsupported Windows registration mode "${resolvedMode}"`);
    }
  } else if (channel === 'release') {
    throw new Error(
      'Release Windows packaging requires explicit WINDSHARE_WINDOWS_REGISTRATION_MODE ("classic" or "sparse-msix")',
    );
  } else {
    resolvedMode = 'sparse-msix';
  }

  if (resolvedMode === 'classic' && (trimmedPublisher || trimmedThumbprint)) {
    throw new Error(
      'Classic unsigned packaging does not accept WINDSHARE_PACKAGE_PUBLISHER or WINDSHARE_SIGNING_THUMBPRINT',
    );
  }
  if (channel === 'release' && resolvedMode === 'sparse-msix' && (!trimmedThumbprint || !trimmedPublisher)) {
    throw new Error(
      'Signed sparse-msix release packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
    );
  }

  const derivedVersion = resolveFourPartWindowsVersion({
    packageVersion: trimmedPackageVersion,
    releaseVersion: trimmedRelease,
  });

  const config = identity({
    channel,
    publisher: resolvedMode === 'sparse-msix' ? (trimmedPublisher ?? undefined) : undefined,
    version: derivedVersion ?? undefined,
    architecture,
    registrationMode: resolvedMode,
  });

  const displayVersion = trimmedRelease ? trimmedRelease.slice(1) : config.version;

  return {
    config,
    explicitVersion: derivedVersion !== null,
    releaseVersion: trimmedRelease,
    releaseCommit: trimmedCommit,
    displayVersion,
    signingThumbprint: trimmedThumbprint,
  };
}

function trimOrNull(value) {
  if (typeof value !== 'string') return null;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : null;
}

function assertInnoSafe(value, label) {
  if (typeof value !== 'string' || value.length === 0) {
    throw new Error(`Inno Setup ${label} must be a non-empty string`);
  }
  if (/[\r\n\0]/u.test(value)) {
    throw new Error(`Inno Setup ${label} must not contain control characters`);
  }
  return value;
}

function escapeInnoString(value, label) {
  return assertInnoSafe(value, label).replaceAll('"', '""');
}

function escapeInnoBraces(value, label) {
  return assertInnoSafe(value, label).replaceAll('{', '{{');
}

function escapePascalString(value, label) {
  return assertInnoSafe(value, label).replaceAll("'", "''");
}

function innoArchitectures(architecture) {
  if (architecture === 'x64') return 'x64compatible';
  if (architecture === 'arm64') return 'arm64';
  throw new Error(`Unsupported Inno Setup architecture "${architecture}"`);
}

export function renderInnoScript({
  config,
  stagingDir,
  outputDir,
  outputBaseName,
  displayVersion,
  compression = 'lzma2',
  includeCli = true,
}) {
  if (!INNO_OUTPUT_BASE_SAFE_PATTERN.test(outputBaseName)) {
    throw new Error(`Unsafe Inno Setup OutputBaseFilename "${outputBaseName}"`);
  }
  const arch = innoArchitectures(config.architecture);
  const clsid = assertInnoSafe(config.clsid, 'clsid');
  const clsidBraceInno = `{{${clsid}}`;
  const verbKey = assertInnoSafe(config.verbKey, 'verbKey');
  const packageName = assertInnoSafe(config.name, 'name');
  const displayName = escapeInnoString(config.displayName, 'displayName');
  const escapedDisplayVersion = escapeInnoString(displayVersion, 'displayVersion');
  const escapedStaging = escapeInnoString(stagingDir, 'stagingDir');
  const escapedOutput = escapeInnoString(outputDir, 'outputDir');
  const isSparseMsix = config.registrationMode === 'sparse-msix';
  const isDevelopment = config.channel === 'development';

  const tasks = [
    `Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"; Flags: unchecked`,
    isSparseMsix
      ? `Name: "contextmenu"; Description: "Register Windows package identity, File Explorer context menu, and Windows Share"; GroupDescription: "Windows Shell integration:"`
      : `Name: "contextmenu"; Description: "Add ""Share with WindShare"" to File Explorer context menu"; GroupDescription: "File Explorer integration:"`,
  ];
  if (includeCli) {
    tasks.push(`Name: "addtopath"; Description: "Add wind CLI to your user PATH"; GroupDescription: "Command-line tools:"`);
  }

  const files = [
    `Source: "${escapedStaging}\\windshare.exe"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare_host.dll"; DestDir: "{app}"; Flags: ignoreversion`,
    // Explorer may hold windshare_shell.dll loaded in-process. Under PrivilegesRequired=lowest,
    // restartreplace/uninsrestartdelete have no effect, so MoveAsideLockedShellDll renames any
    // locked DLL aside on NTFS before installing the replacement without touching Explorer.
    `Source: "${escapedStaging}\\windshare_shell.dll"; DestDir: "{app}"; Flags: ignoreversion; BeforeInstall: MoveAsideLockedShellDll`,
    `Source: "${escapedStaging}\\windshare.ico"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare-app.ico"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\NOTICE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\THIRD_PARTY_LICENSES\\*"; DestDir: "{app}\\THIRD_PARTY_LICENSES"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    `Source: "${escapedStaging}\\README.txt"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\identity\\*"; DestDir: "{app}\\identity"; Flags: ignoreversion recursesubdirs createallsubdirs`,
  ];
  if (includeCli) {
    files.push(`Source: "${escapedStaging}\\wind.exe"; DestDir: "{app}"; Flags: ignoreversion`);
  }
  if (isSparseMsix) {
    files.push(
      `Source: "${escapedStaging}\\resources.pri"; DestDir: "{app}"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\identity.msix"; DestDir: "{app}"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\register-identity.ps1"; DestDir: "{app}"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\Assets\\*"; DestDir: "{app}\\Assets"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    );
  }

  // Register classic verbs under AllFilesystemObjects so single files, folders, and mixed
  // file+folder multi-selections resolve one shared IExplorerCommand verb cleanly.
  const registry = isSparseMsix
    ? [
      // Clear any classic COM shell entries left by an earlier unsigned install so
      // upgrading to a signed Sparse Package never produces duplicate context menu items.
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\AllFilesystemObjects\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
    ]
    : [
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}"; ValueType: string; ValueName: ""; ValueData: "WindShare Explorer Command"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: ""; ValueData: "{app}\\windshare_shell.dll"; Flags: uninsdeletekey; Tasks: contextmenu`,
      // Win32 COM InprocServer32 spells STA as "Apartment" (unlike MSIX AppxManifest's ThreadingModel="STA").
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: "ThreadingModel"; ValueData: "Apartment"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\AllFilesystemObjects\\shell\\${verbKey}"; ValueType: string; ValueName: "ExplorerCommandHandler"; ValueData: "${clsidBraceInno}"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\AllFilesystemObjects\\shell\\${verbKey}"; ValueType: string; ValueName: "MultiSelectModel"; ValueData: "Player"; Flags: uninsdeletekey; Tasks: contextmenu`,
      // Clear legacy split file/directory keys if present from earlier dev builds.
      `Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
    ];

  const runEntries = [
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent`,
  ];

  const devFlag = isDevelopment ? ' -DevelopmentRegistration' : '';
  const escapedPackageNamePascal = escapePascalString(packageName, 'packageName');
  const escapedClsidPascal = escapePascalString(clsid, 'clsid');
  const escapedVerbKeyPascal = escapePascalString(verbKey, 'verbKey');

  const registrationHelpers = isSparseMsix
    ? `
procedure RunRegisterIdentity(const ExtraArgs: String; const ActionLabel: String);
var
  PowerShell, Params: String;
  ResultCode: Integer;
begin
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -ExecutionPolicy Bypass -File "' + ExpandConstant('{app}\\register-identity.ps1') + '" -InstallDir "' + ExpandConstant('{app}') + '"' + ExtraArgs;
  if not Exec(PowerShell, Params, ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, ResultCode) then
    RaiseException(ActionLabel + ' failed: could not launch Windows PowerShell.');
  if ResultCode <> 0 then
    RaiseException(ActionLabel + ' failed with exit code ' + IntToStr(ResultCode) + '. Sparse Package registration requires Windows 11 (build 22000+) and a trusted certificate (or Developer Mode for development builds).');
end;
`
    : `
procedure RemoveClassicContextMenu;
begin
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\CLSID\\{${escapedClsidPascal}}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\AllFilesystemObjects\\shell\\${escapedVerbKeyPascal}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\*\\shell\\${escapedVerbKeyPascal}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\Directory\\shell\\${escapedVerbKeyPascal}');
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
    'Software\\Classes\\Local Settings\\Software\\Microsoft\\Windows\\CurrentVersion\\AppModel\\Repository\\Packages',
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

procedure RemoveStaleSparsePackageIfPresent;
var
  PowerShell, Params: String;
  ResultCode: Integer;
begin
  if not HasInstalledSparsePackage('${escapedPackageNamePascal}') then
    Exit;
  PowerShell := ExpandConstant('{sys}\\WindowsPowerShell\\v1.0\\powershell.exe');
  Params := '-NoProfile -NonInteractive -Command "Get-AppxPackage -Name ''${escapedPackageNamePascal}'' -ErrorAction SilentlyContinue | Remove-AppxPackage"';
  Exec(PowerShell, Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
end;
`;

  const postInstallRegistration = isSparseMsix
    ? `    if WizardIsTaskSelected('contextmenu') then
      RunRegisterIdentity('${devFlag}', 'Windows Sparse Package registration')
    else
      RunRegisterIdentity(' -Uninstall', 'Windows Sparse Package unregistration');
`
    : `    RemoveStaleSparsePackageIfPresent;
    if not WizardIsTaskSelected('contextmenu') then
      RemoveClassicContextMenu;
`;

  const uninstallRegistration = isSparseMsix
    ? `    if FileExists(ExpandConstant('{app}\\register-identity.ps1')) then
      RunRegisterIdentity(' -Uninstall', 'Windows Sparse Package unregistration');
`
    : `    RemoveClassicContextMenu;
`;

  const postInstallPathUpdate = includeCli
    ? `    if WizardIsTaskSelected('addtopath') then
      AddDirToUserPath(ExpandConstant('{app}'))
    else
      RemoveDirFromUserPath(ExpandConstant('{app}'));
`
    : '';

  const postUninstallPathUpdate = includeCli
    ? `    RemoveDirFromUserPath(ExpandConstant('{app}'));
`
    : '';

  return `; Generated by desktop/install/windows/inno.mjs
[Setup]
AppId={{${assertInnoSafe(config.innoAppId, 'innoAppId')}}
AppName=${displayName}
AppVersion=${escapedDisplayVersion}
AppVerName=${displayName} ${escapedDisplayVersion}
VersionInfoVersion=${assertInnoSafe(config.version, 'version')}
VersionInfoProductName=WindShare
VersionInfoCompany=WindShare
AppPublisher=WindShare
AppPublisherURL=https://ws.ourworld.top
AppSupportURL=https://github.com/WindShare/windshare
DefaultDirName={localappdata}\\Programs\\${assertInnoSafe(config.installSubdir, 'installSubdir')}
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=
ArchitecturesAllowed=${arch}
ArchitecturesInstallIn64BitMode=${arch}
OutputDir=${escapedOutput}
OutputBaseFilename=${outputBaseName}
SetupIconFile=${escapedStaging}\\windshare-app.ico
UninstallDisplayIcon={app}\\windshare.exe
UninstallDisplayName=${displayName}
Compression=${assertInnoSafe(compression, 'compression')}
SolidCompression=yes
WizardStyle=modern
ChangesAssociations=yes
ChangesEnvironment=yes
; Limit Restart Manager strictly to WindShare executables so Setup never closes Explorer
; when windshare_shell.dll is loaded in-process.
CloseApplications=yes
CloseApplicationsFilter=windshare.exe,wind.exe
RestartApplications=no
ShowLanguageDialog=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
${tasks.join('\n')}

[Files]
${files.join('\n')}

[Icons]
Name: "{autoprograms}\\${displayName}"; Filename: "{app}\\windshare.exe"
Name: "{autodesktop}\\${displayName}"; Filename: "{app}\\windshare.exe"; Tasks: desktopicon

[Registry]
${registry.join('\n')}

[Run]
${runEntries.join('\n')}

[UninstallDelete]
Type: filesandordirs; Name: "{localappdata}\\${assertInnoSafe(config.superShareStateRelPath, 'superShareStateRelPath')}"

[Code]
const
  GENERIC_WRITE_ACCESS = $40000000;
  OPEN_EXISTING_DISPOSITION = 3;
  FILE_ATTRIBUTE_NORMAL_FLAG = $80;
  INVALID_HANDLE = -1;

function ExpandEnvironmentStringsW(lpSrc: String; lpDst: String; nSize: DWORD): DWORD;
  external 'ExpandEnvironmentStringsW@kernel32.dll stdcall';

function CreateFileW(
  lpFileName: String;
  dwDesiredAccess: DWORD;
  dwShareMode: DWORD;
  lpSecurityAttributes: LongInt;
  dwCreationDisposition: DWORD;
  dwFlagsAndAttributes: DWORD;
  hTemplateFile: LongInt
): LongInt;
  external 'CreateFileW@kernel32.dll stdcall';

function CloseHandle(hObject: LongInt): BOOL;
  external 'CloseHandle@kernel32.dll stdcall';

function IsFileInUse(const FilePath: String): Boolean;
var
  Handle: LongInt;
begin
  Result := False;
  if not FileExists(FilePath) then
    Exit;
  Handle := CreateFileW(
    FilePath,
    GENERIC_WRITE_ACCESS,
    0,
    0,
    OPEN_EXISTING_DISPOSITION,
    FILE_ATTRIBUTE_NORMAL_FLAG,
    0
  );
  if Handle = INVALID_HANDLE then
    Result := True
  else
    CloseHandle(Handle);
end;

function ExpandEnvPath(const Value: String): String;
var
  Buffer: String;
  Needed: DWORD;
begin
  Result := Value;
  if Pos('%', Value) = 0 then
    Exit;
  SetLength(Buffer, 4096);
  Needed := ExpandEnvironmentStringsW(Value, Buffer, Length(Buffer));
  if (Needed > 1) and (Needed <= Length(Buffer)) then
    Result := Copy(Buffer, 1, Needed - 1);
end;

function NormalizePathEntry(const Value: String): String;
var
  S: String;
begin
  S := Trim(Value);
  if (Length(S) >= 2) and (S[1] = '"') and (S[Length(S)] = '"') then
    S := Copy(S, 2, Length(S) - 2);
  S := Trim(ExpandEnvPath(S));
  while (Length(S) > 3) and (S[Length(S)] = '\\') do
    Delete(S, Length(S), 1);
  Result := Lowercase(S);
end;

procedure AddDirToUserPath(const Dir: String);
var
  CurrentPath, Remaining, Entry, NormalizedTarget, NewPath: String;
  SepPos: Integer;
begin
  NormalizedTarget := NormalizePathEntry(Dir);
  if NormalizedTarget = '' then
    Exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, 'Environment', 'Path', CurrentPath) then
    CurrentPath := '';
  Remaining := CurrentPath;
  while Remaining <> '' do
  begin
    SepPos := Pos(';', Remaining);
    if SepPos > 0 then
    begin
      Entry := Copy(Remaining, 1, SepPos - 1);
      Delete(Remaining, 1, SepPos);
    end
    else
    begin
      Entry := Remaining;
      Remaining := '';
    end;
    if NormalizePathEntry(Entry) = NormalizedTarget then
      Exit;
  end;
  if CurrentPath = '' then
    NewPath := Dir
  else if CurrentPath[Length(CurrentPath)] = ';' then
    NewPath := CurrentPath + Dir
  else
    NewPath := CurrentPath + ';' + Dir;
  // Preserve REG_EXPAND_SZ so %USERPROFILE% and similar references in user PATH keep expanding.
  RegWriteExpandStringValue(HKEY_CURRENT_USER, 'Environment', 'Path', NewPath);
end;

procedure RemoveDirFromUserPath(const Dir: String);
var
  CurrentPath, Remaining, Entry, NormalizedTarget, Rebuilt: String;
  SepPos: Integer;
  Changed: Boolean;
begin
  NormalizedTarget := NormalizePathEntry(Dir);
  if NormalizedTarget = '' then
    Exit;
  if not RegQueryStringValue(HKEY_CURRENT_USER, 'Environment', 'Path', CurrentPath) then
    Exit;
  Remaining := CurrentPath;
  Rebuilt := '';
  Changed := False;
  while Remaining <> '' do
  begin
    SepPos := Pos(';', Remaining);
    if SepPos > 0 then
    begin
      Entry := Copy(Remaining, 1, SepPos - 1);
      Delete(Remaining, 1, SepPos);
    end
    else
    begin
      Entry := Remaining;
      Remaining := '';
    end;
    if Trim(Entry) = '' then
      Continue;
    if NormalizePathEntry(Entry) = NormalizedTarget then
    begin
      Changed := True;
      Continue;
    end;
    if Rebuilt = '' then
      Rebuilt := Entry
    else
      Rebuilt := Rebuilt + ';' + Entry;
  end;
  if Changed then
    RegWriteExpandStringValue(HKEY_CURRENT_USER, 'Environment', 'Path', Rebuilt);
end;

procedure MoveAsideFile(const TargetPath, DestBase: String);
var
  Attempt: Integer;
  Candidate: String;
begin
  if not FileExists(TargetPath) then
    Exit;
  if DeleteFile(TargetPath) then
    Exit;
  for Attempt := 0 to 99 do
  begin
    Candidate := DestBase + '.' + GetDateTimeString('yyyymmddhhnnss', #0, #0) + '.' + IntToStr(Attempt) + '.old';
    if not FileExists(Candidate) then
    begin
      if RenameFile(TargetPath, Candidate) then
        Exit;
    end;
  end;
end;

procedure SweepStaleShellDlls(const AppDir: String; const EvacuateToTemp: Boolean);
var
  FindRec: TFindRec;
  FilePath, TempBase: String;
begin
  TempBase := AddBackslash(ExpandConstant('{localappdata}\\Temp')) + 'windshare-shell-stale';
  if FindFirst(AddBackslash(AppDir) + 'windshare_shell.dll.*.old', FindRec) then
  begin
    try
      repeat
        FilePath := AddBackslash(AppDir) + FindRec.Name;
        if not DeleteFile(FilePath) then
        begin
          if EvacuateToTemp then
            MoveAsideFile(FilePath, TempBase);
        end;
      until not FindNext(FindRec);
    finally
      FindClose(FindRec);
    end;
  end;
end;

procedure MoveAsideLockedShellDll;
var
  AppDir, DllPath: String;
begin
  AppDir := ExpandConstant('{app}');
  SweepStaleShellDlls(AppDir, False);
  DllPath := AddBackslash(AppDir) + 'windshare_shell.dll';
  MoveAsideFile(DllPath, DllPath);
end;

procedure EvacuateLockedShellDllForUninstall;
var
  AppDir, DllPath, TempBase: String;
begin
  AppDir := ExpandConstant('{app}');
  SweepStaleShellDlls(AppDir, True);
  DllPath := AddBackslash(AppDir) + 'windshare_shell.dll';
  TempBase := AddBackslash(ExpandConstant('{localappdata}\\Temp')) + 'windshare-shell-stale';
  MoveAsideFile(DllPath, TempBase);
end;
${registrationHelpers}
function InitializeUninstall(): Boolean;
var
  AppDir: String;
  Answer: Integer;
begin
  Result := True;
  AppDir := ExpandConstant('{app}');
  // Refuse to strip shortcuts, registry entries, or SuperShare state while WindShare
  // is still running, so active shares are never interrupted or left half-uninstalled.
  while IsFileInUse(AddBackslash(AppDir) + 'windshare.exe') or IsFileInUse(AddBackslash(AppDir) + 'windshare_host.dll') do
  begin
    if UninstallSilent() then
    begin
      Result := False;
      Exit;
    end;
    Answer := SuppressibleMsgBox(
      'WindShare is currently running. Close WindShare before uninstalling so active shares can finish cleanly.',
      mbError,
      MB_RETRYCANCEL,
      IDCANCEL
    );
    if Answer <> IDRETRY then
    begin
      Result := False;
      Exit;
    end;
  end;
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
${postInstallPathUpdate}${postInstallRegistration}  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
  begin
${uninstallRegistration}    EvacuateLockedShellDllForUninstall;
  end
  else if CurUninstallStep = usPostUninstall then
  begin
${postUninstallPathUpdate}  end;
end;
`;
}
