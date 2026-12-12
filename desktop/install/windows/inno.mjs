import { fileURLToPath } from 'node:url';
import { WINDOWS_SPARSE_PACKAGE_MODES } from './metadata.mjs';

const installerSources = fileURLToPath(new URL('.', import.meta.url));
const chineseMessages = fileURLToPath(new URL('../../../third_party/inno/ChineseSimplified.isl', import.meta.url));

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

function innoArchitecture(architecture) {
  if (architecture === 'x64') return { allowed: 'x64compatible', processor: 'paX64' };
  if (architecture === 'arm64') return { allowed: 'arm64', processor: 'paArm64' };
  throw new Error(`Unsupported Inno Setup architecture "${architecture}"`);
}

// Supply these bindings together so a private environment cannot silently use
// the current user's Explorer registration or shortcuts.
function windowsEnvironment(architecture) {
  return {
    setupArchitecture: architecture,
    nativeArchitecture: 'auto',
    classesKey: 'Software\\Classes',
    programs: '{autoprograms}',
    desktop: '{autodesktop}',
  };
}

export function renderInnoScript({
  config,
  stagingDir,
  outputDir,
  outputBaseName,
  displayVersion,
  compression = 'lzma2',
  environment = windowsEnvironment(config.architecture),
  setupIconFile = null,
}) {
  if (!INNO_OUTPUT_BASE_SAFE_PATTERN.test(outputBaseName)) {
    throw new Error(`Unsafe Inno Setup OutputBaseFilename "${outputBaseName}"`);
  }
  const arch = innoArchitecture(environment.setupArchitecture).allowed;
  const nativeProcessor = environment.nativeArchitecture === 'auto'
    ? 'ProcessorArchitecture'
    : innoArchitecture(environment.nativeArchitecture).processor;
  const classesKey = assertInnoSafe(environment.classesKey, 'classesKey');
  const programs = escapeInnoString(environment.programs, 'programs');
  const desktop = escapeInnoString(environment.desktop, 'desktop');
  const clsid = assertInnoSafe(config.clsid, 'clsid');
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

  const contextMenuMessage = isSparseMsix ? 'ExplorerAndShare' : 'ExplorerMenu';

  const files = [
    `Source: "${escapedStaging}\\identity\\desktop.id"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\windshare.exe"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
    `Source: "${escapedStaging}\\windshare_host.dll"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
    `Source: "${escapedStaging}\\windshare_shell.dll"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
    `Source: "${escapedStaging}\\windshare.ico"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\NOTICE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\THIRD_PARTY_LICENSES\\*"; DestDir: "{app}\\THIRD_PARTY_LICENSES"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    `Source: "${escapedStaging}\\README.txt"; DestDir: "{app}"; Flags: ignoreversion`,
  ];
  if (isSparseMsix) {
    files.push(
      `Source: "${escapedStaging}\\resources.resfiles"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
      `Source: "${escapedStaging}\\resources.pri"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
      `Source: "${escapedStaging}\\register-identity.ps1"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
      `Source: "${escapedStaging}\\identity\\identity.json"; DestDir: "{code:CandidateDir}\\identity"; Flags: ignoreversion uninsneveruninstall`,
      `Source: "${escapedStaging}\\Assets\\*.png"; DestDir: "{code:CandidateDir}\\Assets"; Flags: ignoreversion uninsneveruninstall`,
    );
    if (isSignedSparseMsix) {
      files.push(`Source: "${escapedStaging}\\identity.msix"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`);
    } else {
      files.push(`Source: "${escapedStaging}\\identity\\AppxManifest.xml"; DestDir: "{code:CandidateDir}\\identity"; Flags: ignoreversion uninsneveruninstall`);
    }
  }

  // The probe runs last, after every runtime file is in the same private directory.
  // Generation cleanup is owned by Setup, outside Inno's append-only uninstall log.
  files.push(`Source: "${escapedStaging}\\windshare-launcher.exe"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall; AfterInstall: VerifyCandidate`);

  const runEntries = [
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent; Check: CanLaunch`,
  ];

  const uninstallDeleteEntries = [
    `Type: files; Name: "{app}\\windshare.exe"`,
    `Type: filesandordirs; Name: "{localappdata}\\${assertInnoSafe(config.superShareStateRelPath, 'superShareStateRelPath')}"`,
  ];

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
; The options page links back to the native picker for custom installs.
DisableDirPage=no
DirExistsWarning=no
AlwaysShowDirOnReadyPage=yes
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=
ArchitecturesAllowed=${arch}
ArchitecturesInstallIn64BitMode=${arch}
OutputDir=${escapedOutput}
OutputBaseFilename=${outputBaseName}
${setupIconFile === null ? '' : `SetupIconFile=${escapeInnoString(setupIconFile, 'setupIconFile')}`}
UninstallDisplayIcon={app}\\windshare.exe
UninstallDisplayName=${displayName}
Compression=${assertInnoSafe(compression, 'compression')}
SolidCompression=yes
WizardStyle=modern
ChangesAssociations=yes
SetupMutex=WindShare-Setup-${innoAppId}
CloseApplications=no
CloseApplicationsFilter=windshare.exe
RestartApplications=no
ShowLanguageDialog=no
UsePreviousLanguage=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"
Name: "chinesesimplified"; MessagesFile: "${chineseMessages}"
#define DesktopName "${displayName}"
#define ExplorerSuffix "${config.channel === 'development' ? ' (Dev)' : ''}"
#include "${installerSources}messages.iss"

[Tasks]
Name: "contextmenu"; Description: "{cm:${contextMenuMessage}}"; Check: CanOfferContextMenu
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; Flags: unchecked

[Files]
${files.join('\n')}

; Inno Setup owns Start Menu and Desktop shortcuts across both classic and sparse-msix modes
; (AppxManifest.xml sets AppListEntry="none" so Windows never duplicates Start Menu entries).
[Icons]
Name: "${programs}\\${displayName}"; Filename: "{app}\\windshare.exe"; Check: IsVerified
Name: "${desktop}\\${displayName}"; Filename: "{app}\\windshare.exe"; Tasks: desktopicon; Check: IsVerified

[Run]
${runEntries.join('\n')}

[UninstallDelete]
${uninstallDeleteEntries.join('\n')}

[Code]
#define DesktopId "${innoAppId}"
#define NativeProcessor "${nativeProcessor}"
#define ShellClasses "${classesKey}"
#define ShellClass "${clsid}"
#define ShellVerb "${verbKey}"
#define PackageName "${packageName}"
${isSparseMsix ? '#define SparsePackage' : ''}
#define InstallerVersion "${config.version}"
#define InstallerMode "${isSparseMsix ? (useDevelopmentRegistration ? 'manifest' : 'msix') : 'classic'}"
#define InstallChannel "${config.channel}"
const
  DesktopAppId = '{#DesktopId}';
  PackageVersion = '{#InstallerVersion}';
  PackageMode = '{#InstallerMode}';
  InstallChannel = '{#InstallChannel}';
  IdentityName = '{#PackageName}';
  ShellArchitecture = '${config.architecture}';
  UninstallKey = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + DesktopAppId + '}_is1';

#include "${installerSources}diagnostics.iss"
#include "${installerSources}running-files.iss"
#include "${installerSources}generations.iss"
#include "${installerSources}shell.iss"
#include "${installerSources}destination.iss"
#include "${installerSources}installation.iss"
#include "${installerSources}activation.iss"
#include "${installerSources}lifecycle.iss"
#include "${installerSources}wizard.iss"
`;
}
