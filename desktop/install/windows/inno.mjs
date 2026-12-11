import { WINDOWS_SPARSE_PACKAGE_MODES } from './metadata.mjs';
import { renderInnoCodeSection } from './inno-code.mjs';

const INNO_OUTPUT_BASE_SAFE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/u;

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
}) {
  if (!INNO_OUTPUT_BASE_SAFE_PATTERN.test(outputBaseName)) {
    throw new Error(`Unsafe Inno Setup OutputBaseFilename "${outputBaseName}"`);
  }
  const arch = innoArchitectures(config.architecture);
  const clsid = assertInnoSafe(config.clsid, 'clsid');
  const clsidBraceInno = `{{${clsid}}`;
  const verbKey = assertInnoSafe(config.verbKey, 'verbKey');
  const packageName = assertInnoSafe(config.name, 'name');
  const innoAppId = assertInnoSafe(config.innoAppId, 'innoAppId');
  const displayName = escapeInnoString(config.displayName, 'displayName');
  const escapedDisplayVersion = escapeInnoString(displayVersion, 'displayVersion');
  const escapedStaging = escapeInnoString(stagingDir, 'stagingDir');
  const escapedOutput = escapeInnoString(outputDir, 'outputDir');
  const isSparseMsix = config.registrationMode === 'sparse-msix';
  if (isSparseMsix && !WINDOWS_SPARSE_PACKAGE_MODES.includes(config.sparsePackageMode)) {
    throw new Error(`Unsupported Windows sparse package mode "${config.sparsePackageMode}"`);
  }
  const isSignedSparseMsix = isSparseMsix && config.sparsePackageMode === 'signed-msix';
  const useDevelopmentRegistration = isSparseMsix && config.sparsePackageMode === 'development-manifest';

  const tasks = [
    `Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"; Flags: unchecked`,
    isSparseMsix
      ? `Name: "contextmenu"; Description: "Register File Explorer context menu and Windows Share"; GroupDescription: "File Explorer integration:"`
      : `Name: "contextmenu"; Description: "Add ""Share with WindShare"" to File Explorer context menu"; GroupDescription: "File Explorer integration:"`,
    `Name: "addtopath"; Description: "Add wind CLI to your user PATH"; GroupDescription: "Command-line tools:"`,
  ];

  const files = [
    `Source: "${escapedStaging}\\windshare.exe"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare_host.dll"; DestDir: "{app}"; Flags: ignoreversion`,
    // Explorer may hold windshare_shell.dll loaded in-process. Under PrivilegesRequired=lowest,
    // restartreplace/uninsrestartdelete have no effect, so MoveAsideLockedShellDll renames any
    // locked DLL aside on NTFS before installing the replacement without touching Explorer.
    `Source: "${escapedStaging}\\windshare_shell.dll"; DestDir: "{app}"; Flags: ignoreversion; BeforeInstall: MoveAsideLockedShellDll`,
    `Source: "${escapedStaging}\\windshare.ico"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\NOTICE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\THIRD_PARTY_LICENSES\\*"; DestDir: "{app}\\THIRD_PARTY_LICENSES"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    `Source: "${escapedStaging}\\README.txt"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\wind.exe"; DestDir: "{app}"; Flags: ignoreversion`,
  ];
  if (isSparseMsix) {
    files.push(
      `Source: "${escapedStaging}\\resources.pri"; DestDir: "{app}"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\register-identity.ps1"; DestDir: "{app}"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\identity\\identity.json"; DestDir: "{app}\\identity"; Flags: ignoreversion`,
      `Source: "${escapedStaging}\\Assets\\*.png"; DestDir: "{app}\\Assets"; Flags: ignoreversion`,
    );
    if (isSignedSparseMsix) {
      files.push(`Source: "${escapedStaging}\\identity.msix"; DestDir: "{app}"; Flags: ignoreversion`);
    } else {
      files.push(`Source: "${escapedStaging}\\identity\\AppxManifest.xml"; DestDir: "{app}\\identity"; Flags: ignoreversion`);
    }
  }

  // Register classic verbs under AllFilesystemObjects so single files, folders, and mixed
  // file+folder multi-selections resolve one shared IExplorerCommand verb cleanly.
  // Sparse Package installs omit [Registry] and remove stale classic entries in ssPostInstall
  // only after RegisterSparsePackage succeeds (or when contextmenu is explicitly unchecked).
  const registrySection = isSparseMsix
    ? ''
    : `[Registry]
Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}"; ValueType: string; ValueName: ""; ValueData: "WindShare Explorer Command"; Flags: uninsdeletekey; Tasks: contextmenu
Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: ""; ValueData: "{app}\\windshare_shell.dll"; Flags: uninsdeletekey; Tasks: contextmenu
; Win32 COM InprocServer32 spells STA as "Apartment" (unlike MSIX AppxManifest's ThreadingModel="STA").
Root: HKCU; Subkey: "Software\\Classes\\CLSID\\${clsidBraceInno}\\InprocServer32"; ValueType: string; ValueName: "ThreadingModel"; ValueData: "Apartment"; Flags: uninsdeletekey; Tasks: contextmenu
Root: HKCU; Subkey: "Software\\Classes\\AllFilesystemObjects\\shell\\${verbKey}"; ValueType: string; ValueName: "ExplorerCommandHandler"; ValueData: "${clsidBraceInno}"; Flags: uninsdeletekey; Tasks: contextmenu
Root: HKCU; Subkey: "Software\\Classes\\AllFilesystemObjects\\shell\\${verbKey}"; ValueType: string; ValueName: "MultiSelectModel"; ValueData: "Player"; Flags: uninsdeletekey; Tasks: contextmenu
; Clear legacy split file/directory keys if present from earlier dev builds.
Root: HKCU; Subkey: "Software\\Classes\\*\\shell\\${verbKey}"; Flags: dontcreatekey deletekey
Root: HKCU; Subkey: "Software\\Classes\\Directory\\shell\\${verbKey}"; Flags: dontcreatekey deletekey`;

  const launchCheck = isSparseMsix ? '; Check: not IsRegistrationFailed' : '';
  const runEntries = [
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent${launchCheck}`,
  ];

  const codeSection = renderInnoCodeSection({
    isSparseMsix,
    useDevelopmentRegistration,
    innoAppId,
    packageName,
    clsid,
    verbKey,
    assertInnoSafe,
  });

  const uninstallDeleteEntries = [
    `Type: filesandordirs; Name: "{localappdata}\\${assertInnoSafe(config.superShareStateRelPath, 'superShareStateRelPath')}"`,
    // Development Add-AppxPackage -Register creates Windows AppX metadata under {app}\identity;
    // keep these rules across both modes so uninstall stays clean even after sparse-msix -> classic
    // switches or manual dev registrations.
    `Type: filesandordirs; Name: "{app}\\identity\\microsoft.system.package.metadata"`,
    `Type: dirifempty; Name: "{app}\\identity"`,
  ];

  // Disable Inno Setup's built-in ChangesEnvironment broadcast: during uninstall it runs inside
  // PerformUninstall *before* CurUninstallStepChanged(usPostUninstall) cleans up user PATH, and it
  // broadcasts unconditionally even when PATH did not change. inno-path-code.mjs owns
  // WM_SETTINGCHANGE("Environment") and fires once after each actual HKCU\Environment\Path
  // mutation on both install and uninstall.
  return `; Generated by desktop/install/windows/inno.mjs
[Setup]
AppId={{${innoAppId}}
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
ChangesEnvironment=no
; Never let Windows Restart Manager shut down WindShare, wind, or Explorer during install/upgrade:
; PrepareToInstall explicitly guards running app binaries so active shares finish cleanly, while
; MoveAsideLockedShellDll handles locked windshare_shell.dll in-place on NTFS without touching Explorer.
; Keep CloseApplicationsFilter excluding windshare_shell.dll in case a caller passes /CLOSEAPPLICATIONS.
CloseApplications=no
CloseApplicationsFilter=windshare.exe,wind.exe
RestartApplications=no
ShowLanguageDialog=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
${tasks.join('\n')}

[Files]
${files.join('\n')}

; Inno Setup owns Start Menu and Desktop shortcuts across both classic and sparse-msix modes
; (AppxManifest.xml sets AppListEntry="none" so Windows never duplicates Start Menu entries).
[Icons]
Name: "{autoprograms}\\${displayName}"; Filename: "{app}\\windshare.exe"
Name: "{autodesktop}\\${displayName}"; Filename: "{app}\\windshare.exe"; Tasks: desktopicon
${registrySection ? `\n${registrySection}\n` : ''}
[Run]
${runEntries.join('\n')}

[UninstallDelete]
${uninstallDeleteEntries.join('\n')}

${codeSection}`;
}
