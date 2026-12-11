import {
  WINDOWS_REGISTRATION_MODES,
  identity,
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
} from '../identity.mjs';
import { renderInnoCodeSection } from './inno-code.mjs';

const CANONICAL_COMMIT_PATTERN = /^[0-9a-f]{40}$/u;
const INNO_OUTPUT_BASE_SAFE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/u;

export function windowsInstallerFilename({
  releaseVersion,
  goArch,
  profile,
  channel = 'development',
  registrationMode = 'classic',
}) {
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
  if (!['development', 'release'].includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  const resolvedMode = registrationMode ?? 'classic';
  if (!WINDOWS_REGISTRATION_MODES.includes(resolvedMode)) {
    throw new Error(`Unsupported Windows registration mode "${resolvedMode}"`);
  }
  if (channel === 'release') {
    return `windshare-desktop-release-windows-${goArch}-${profile}-${resolvedMode}.exe`;
  }
  const suffixParts = [goArch, profile];
  if (resolvedMode === 'sparse-msix') {
    suffixParts.push('sparse-msix');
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
 * - Development builds default to `classic` (works on Windows 10/11 without Developer
 *   Mode or temporary certificates) and allow explicit `sparse-msix` when testing
 *   Windows 11 package identity and Windows Share Target integration.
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
    resolvedMode = 'classic';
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
      ? `Name: "contextmenu"; Description: "Register File Explorer context menu and Windows Share"; GroupDescription: "File Explorer integration:"`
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

  const codeSection = renderInnoCodeSection({
    isSparseMsix,
    isDevelopment,
    includeCli,
    packageName,
    clsid,
    verbKey,
    assertInnoSafe,
  });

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

${codeSection}`;
}
