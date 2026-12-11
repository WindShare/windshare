import { identity, releaseVersionToWindowsVersion } from '../identity.mjs';

const CANONICAL_COMMIT_PATTERN = /^[0-9a-f]{40}$/u;
const INNO_OUTPUT_BASE_SAFE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/u;

export function windowsInstallerFilename({ releaseVersion, goArch, profile }) {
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
  return `windshare-desktop-windows-${goArch}-${profile}.exe`;
}

/**
 * Resolves the Windows packaging plan from environment configuration.
 *
 * Signed release builds require both a signing thumbprint and publisher so
 * signing is never silently downgraded. Unsigned release builds fall back to
 * classic HKCU COM Explorer integration so users can install without a paid
 * code-signing certificate until free open-source signing is configured.
 */
export function resolveWindowsPackagingPlan({
  channel = 'development',
  releaseVersion = null,
  releaseCommit = null,
  packageVersion = null,
  architecture = 'x64',
  signingThumbprint = null,
  publisher = null,
} = {}) {
  const trimmedRelease = trimOrNull(releaseVersion);
  const trimmedCommit = trimOrNull(releaseCommit);
  const trimmedPackageVersion = trimOrNull(packageVersion);
  const trimmedThumbprint = trimOrNull(signingThumbprint);
  const trimmedPublisher = trimOrNull(publisher);

  if (trimmedCommit && !CANONICAL_COMMIT_PATTERN.test(trimmedCommit)) {
    throw new Error('WINDSHARE_RELEASE_COMMIT must be a 40-character lowercase hex SHA');
  }
  if (trimmedRelease && !trimmedCommit) {
    // Allow local release packaging without a commit stamp when invoked manually,
    // while enforcing exact stamping in CI release jobs that pass both.
  }

  let registrationMode = 'sparse-msix';
  if (channel === 'release') {
    const hasThumbprint = Boolean(trimmedThumbprint);
    const hasPublisher = Boolean(trimmedPublisher);
    if (hasThumbprint !== hasPublisher) {
      throw new Error(
        'Signed release packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
      );
    }
    registrationMode = hasThumbprint ? 'sparse-msix' : 'classic';
  }

  const derivedVersion = trimmedPackageVersion
    ?? (trimmedRelease ? releaseVersionToWindowsVersion(trimmedRelease) : undefined);

  const config = identity({
    channel,
    publisher: registrationMode === 'sparse-msix' ? (trimmedPublisher ?? undefined) : undefined,
    version: derivedVersion,
    architecture,
    registrationMode,
  });

  const displayVersion = trimmedRelease ? trimmedRelease.slice(1) : config.version;

  return {
    config,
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
  const displayName = escapeInnoString(config.displayName, 'displayName');
  const escapedDisplayVersion = escapeInnoString(displayVersion, 'displayVersion');
  const escapedStaging = escapeInnoString(stagingDir, 'stagingDir');
  const escapedOutput = escapeInnoString(outputDir, 'outputDir');
  const isSparseMsix = config.registrationMode === 'sparse-msix';
  const isDevelopment = config.channel === 'development';

  const tasks = [
    `Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"`,
    isSparseMsix
      ? `Name: "contextmenu"; Description: "Register File Explorer context menu and Windows Share"; GroupDescription: "File Explorer integration:"`
      : `Name: "contextmenu"; Description: "Add ""Share with WindShare"" to File Explorer context menu"; GroupDescription: "File Explorer integration:"`,
  ];
  if (includeCli) {
    tasks.push(`Name: "addtopath"; Description: "Add wind CLI to your user PATH"; GroupDescription: "Command-line tools:"`);
  }

  const files = [
    `Source: "${escapedStaging}\\windshare.exe"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare_host.dll"; DestDir: "{app}"; Flags: ignoreversion`,
    // Explorer may hold windshare_shell.dll loaded in-process; restartreplace/uninsrestartdelete
    // ensures upgrades and removals never fail when Explorer has not unloaded idle COM servers.
    `Source: "${escapedStaging}\\windshare_shell.dll"; DestDir: "{app}"; Flags: ignoreversion restartreplace uninsrestartdelete`,
    `Source: "${escapedStaging}\\windshare.ico"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare-app.ico"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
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

  const registry = isSparseMsix
    ? [
      // Clear any classic COM shell entries left by an earlier unsigned install so
      // upgrading to a signed Sparse Package never produces duplicate context menu items.
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
      `Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`,
    ]
    : [
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}"; ValueType: string; ValueName: ""; ValueData: "WindShare Explorer Command"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: ""; ValueData: "{app}\\windshare_shell.dll"; Flags: uninsdeletekey; Tasks: contextmenu`,
      // Win32 COM InprocServer32 spells STA as "Apartment" (unlike MSIX AppxManifest's ThreadingModel="STA").
      `Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: "ThreadingModel"; ValueData: "Apartment"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; ValueType: string; ValueName: "ExplorerCommandHandler"; ValueData: "${clsidBraceInno}"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; ValueType: string; ValueName: "MultiSelectModel"; ValueData: "Player"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; ValueType: string; ValueName: "ExplorerCommandHandler"; ValueData: "${clsidBraceInno}"; Flags: uninsdeletekey; Tasks: contextmenu`,
      `Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; ValueType: string; ValueName: "MultiSelectModel"; ValueData: "Player"; Flags: uninsdeletekey; Tasks: contextmenu`,
    ];

  const runEntries = [];
  if (isSparseMsix) {
    const devFlag = isDevelopment ? ' -DevelopmentRegistration' : '';
    runEntries.push(
      `Filename: "{sys}\\WindowsPowerShell\\v1.0\\powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\\register-identity.ps1"" -InstallDir ""{app}""${devFlag}"; StatusMsg: "Registering File Explorer and Windows Share integration..."; Flags: runhidden waituntilterminated; Tasks: contextmenu`,
    );
  }
  runEntries.push(
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent`,
  );

  const uninstallRun = isSparseMsix
    ? [
      `[UninstallRun]`,
      `Filename: "{sys}\\WindowsPowerShell\\v1.0\\powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\\register-identity.ps1"" -InstallDir ""{app}"" -Uninstall"; RunOnceId: "WindShareUnregisterIdentity"; Flags: runhidden waituntilterminated`,
      '',
    ].join('\n')
    : '';

  const classicCleanupCode = isSparseMsix
    ? ''
    : `
procedure RemoveClassicContextMenu;
begin
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\CLSID\\{${clsid}}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\*\\shell\\${verbKey}');
  RegDeleteKeyIncludingSubkeys(HKEY_CURRENT_USER, 'Software\\Classes\\Directory\\shell\\${verbKey}');
end;
`;

  const postInstallClassicGuard = isSparseMsix
    ? ''
    : `    if not WizardIsTaskSelected('contextmenu') then
      RemoveClassicContextMenu;
`;

  const postInstallPathUpdate = includeCli
    ? `    if WizardIsTaskSelected('addtopath') then
      AddDirToUserPath(ExpandConstant('{app}'));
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
LicenseFile=${escapedStaging}\\LICENSE
Compression=${assertInnoSafe(compression, 'compression')}
SolidCompression=yes
WizardStyle=modern
ChangesAssociations=yes
ChangesEnvironment=yes
CloseApplications=yes
CloseApplicationsFilter=*.exe,*.dll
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

${uninstallRun}[UninstallDelete]
Type: filesandordirs; Name: "{localappdata}\\${assertInnoSafe(config.superShareStateRelPath, 'superShareStateRelPath')}"

[Code]
function NormalizePathEntry(const Value: String): String;
var
  S: String;
begin
  S := Trim(Value);
  if (Length(S) >= 2) and (S[1] = '"') and (S[Length(S)] = '"') then
    S := Copy(S, 2, Length(S) - 2);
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
${classicCleanupCode}
procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
${postInstallPathUpdate}${postInstallClassicGuard}  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usPostUninstall then
  begin
${postUninstallPathUpdate}  end;
end;
`;
}
