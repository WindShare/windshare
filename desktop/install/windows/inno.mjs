import {
  WINDOWS_REGISTRATION_MODES,
  WINDOWS_SPARSE_PACKAGE_MODES,
  identity,
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
} from '../identity.mjs';
import { renderInnoCodeSection } from './inno-code.mjs';

const INSTALL_CHANNELS = Object.freeze(['development', 'release']);
const DESKTOP_PROFILES = Object.freeze(['debug', 'release']);
const WINDOWS_GO_ARCHES = Object.freeze(['amd64', 'arm64']);
const CANONICAL_COMMIT_PATTERN = /^[0-9a-f]{40}$/u;
const INNO_OUTPUT_BASE_SAFE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/u;

export function windowsInstallerFilename({
  releaseVersion,
  goArch,
  profile,
  channel = 'development',
  registrationMode = 'classic',
}) {
  if (!WINDOWS_GO_ARCHES.includes(goArch)) {
    throw new Error(`Unsupported Windows installer architecture "${goArch}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  const resolvedMode = registrationMode ?? 'classic';
  if (!WINDOWS_REGISTRATION_MODES.includes(resolvedMode)) {
    throw new Error(`Unsupported Windows registration mode "${resolvedMode}"`);
  }
  const normalizedRelease = releaseVersion === undefined || releaseVersion === null
    ? null
    : (typeof releaseVersion === 'string' ? trimOrNull(releaseVersion) : releaseVersion);
  if (normalizedRelease !== null) {
    releaseVersionToWindowsVersion(normalizedRelease);
    if (channel !== 'release') {
      throw new Error(
        'Official Windows release installer filename requires channel "release" (use WINDSHARE_PACKAGE_VERSION for development builds)',
      );
    }
    if (profile !== 'release') {
      throw new Error(
        `Official Windows release installer filename requires Cargo "release" profile, got "${profile}"`,
      );
    }
    return `windshare-desktop-${normalizedRelease}-windows-${goArch}.exe`;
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
 * - Stamped release builds (`WINDSHARE_RELEASE_VERSION` + `WINDSHARE_RELEASE_COMMIT`)
 *   are restricted to `channel="release"` and `profile="release"` as an atomic pair
 *   so the installer filename, Inno metadata, `windshare.exe` PE metadata, and bundled
 *   `wind.exe --version` always report one unified identity. Unstamped release-channel
 *   or development builds can still pin a four-part version via `WINDSHARE_PACKAGE_VERSION`.
 * - Development builds default to `classic` (works on Windows 10/11 without Developer
 *   Mode or certificates) and allow explicit `sparse-msix` when testing Windows 11
 *   package identity and Windows Share Target integration:
 *   - without signing credentials: `development-manifest` (loose `AppxManifest.xml`
 *     registration under Developer Mode, no temporary cert or `identity.msix`).
 *   - with paired `WINDSHARE_SIGNING_THUMBPRINT` + `WINDSHARE_PACKAGE_PUBLISHER`:
 *     `signed-msix` (signs binaries, `identity.msix`, and setup `.exe`, and registers
 *     `identity.msix` directly on the development channel).
 */
export function resolveWindowsPackagingPlan({
  channel = 'development',
  profile = 'release',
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

  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  if (channel !== 'release' && (trimmedRelease || trimmedCommit)) {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION and WINDSHARE_RELEASE_COMMIT require WINDSHARE_INSTALL_CHANNEL="release" (use WINDSHARE_PACKAGE_VERSION to pin a development build version)',
    );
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
  const hasSigningPair = Boolean(trimmedThumbprint && trimmedPublisher);
  const hasPartialSigning = Boolean(trimmedThumbprint) !== Boolean(trimmedPublisher);
  if (channel === 'release' && resolvedMode === 'sparse-msix' && !hasSigningPair) {
    throw new Error(
      'Signed sparse-msix release packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
    );
  }
  if (resolvedMode === 'sparse-msix' && hasPartialSigning) {
    throw new Error(
      'Signed sparse-msix packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
    );
  }
  const sparsePackageMode = resolvedMode === 'sparse-msix'
    ? (hasSigningPair ? 'signed-msix' : 'development-manifest')
    : undefined;

  if (trimmedRelease && !trimmedCommit) {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION requires WINDSHARE_RELEASE_COMMIT (40-character lowercase hex SHA) so the installer, windshare.exe, and bundled wind.exe carry one unified release version',
    );
  }
  if (trimmedCommit && !trimmedRelease) {
    throw new Error(
      'WINDSHARE_RELEASE_COMMIT requires WINDSHARE_RELEASE_VERSION (vX.Y.Z); omit both and use WINDSHARE_PACKAGE_VERSION for unstamped release-channel builds',
    );
  }
  if (trimmedRelease && profile !== 'release') {
    throw new Error(
      `Stamped Windows release packaging (WINDSHARE_RELEASE_VERSION=${trimmedRelease}) requires the "release" profile, got "${profile}"`,
    );
  }

  const derivedVersion = resolveFourPartWindowsVersion({
    packageVersion: trimmedPackageVersion,
    releaseVersion: trimmedRelease,
  });

  const config = identity({
    channel,
    publisher: sparsePackageMode === 'signed-msix' ? trimmedPublisher : undefined,
    version: derivedVersion ?? undefined,
    architecture,
    registrationMode: resolvedMode,
    sparsePackageMode,
  });

  const releaseStamp = trimmedRelease
    ? Object.freeze({ version: trimmedRelease, commit: trimmedCommit })
    : null;
  const displayVersion = releaseStamp ? releaseStamp.version.slice(1) : config.version;

  return {
    config,
    profile,
    explicitVersion: derivedVersion !== null,
    releaseStamp,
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
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\NOTICE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\THIRD_PARTY_LICENSES\\*"; DestDir: "{app}\\THIRD_PARTY_LICENSES"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    `Source: "${escapedStaging}\\README.txt"; DestDir: "{app}"; Flags: ignoreversion`,
  ];
  if (includeCli) {
    files.push(`Source: "${escapedStaging}\\wind.exe"; DestDir: "{app}"; Flags: ignoreversion`);
  }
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

  const launchCheck = isSparseMsix ? '; Check: not IsRegistrationFailed' : '';
  const runEntries = [
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent${launchCheck}`,
  ];

  const codeSection = renderInnoCodeSection({
    isSparseMsix,
    useDevelopmentRegistration,
    includeCli,
    innoAppId,
    packageName,
    clsid,
    verbKey,
    assertInnoSafe,
  });

  const uninstallDeleteEntries = [
    `Type: filesandordirs; Name: "{localappdata}\\${assertInnoSafe(config.superShareStateRelPath, 'superShareStateRelPath')}"`,
  ];
  if (isSparseMsix) {
    // Development Add-AppxPackage -Register creates Windows AppX metadata under {app}\identity;
    // remove it on uninstall so {app} can be deleted cleanly after unregistering the package.
    uninstallDeleteEntries.push(
      `Type: filesandordirs; Name: "{app}\\identity\\microsoft.system.package.metadata"`,
    );
  }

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

; Inno Setup owns Start Menu and Desktop shortcuts across both classic and sparse-msix modes
; (AppxManifest.xml sets AppListEntry="none" so Windows never duplicates Start Menu entries).
[Icons]
Name: "{autoprograms}\\${displayName}"; Filename: "{app}\\windshare.exe"
Name: "{autodesktop}\\${displayName}"; Filename: "{app}\\windshare.exe"; Tasks: desktopicon

[Registry]
${registry.join('\n')}

[Run]
${runEntries.join('\n')}

[UninstallDelete]
${uninstallDeleteEntries.join('\n')}

${codeSection}`;
}
