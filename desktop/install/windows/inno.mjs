import { fileURLToPath } from 'node:url';
import { packagedAppUserModelId, WINDOWS_SPARSE_PACKAGE_MODES } from './metadata.mjs';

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
  const shortcutPath = folder =>
    `${assertInnoSafe(folder, 'shortcut folder')}\\${config.displayName}.lnk`.replaceAll("'", "''");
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
    // Setup retires generations separately from Inno's append-only uninstall log.
    `Source: "${escapedStaging}\\windshare-probe.exe"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
    `Source: "${escapedStaging}\\windshare_desktop.dll"; DestDir: "{code:CandidateDir}"; Flags: ignoreversion uninsneveruninstall`,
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

  // The live shortcuts remain owned by shortcuts.iss. Only the private templates
  // use [Icons] because CreateShellLink cannot set System.AppUserModel.ID.
  const packagedId = isSparseMsix ? packagedAppUserModelId(config) : '';
  const iconTemplate = id =>
    `Name: "{tmp}\\${id}"; Filename: "{app}\\windshare.exe"; WorkingDir: "{app}"; AppUserModelID: "${id}"; Flags: uninsneveruninstall`;
  const runEntries = [
    `Filename: "{app}\\windshare.exe"; Description: "{cm:LaunchProgram,${escapeInnoBraces(displayName, 'launchDisplayName')}}"; Flags: nowait postinstall skipifsilent; Check: CanLaunch`,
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
${isSparseMsix ? '#define SparsePackage' : ''}
#include "${installerSources}messages.iss"

[Tasks]
Name: "contextmenu"; Description: "{cm:${contextMenuMessage}}"; Check: CanOfferContextMenu
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; Flags: unchecked

[Files]
${files.join('\n')}

[Icons]
${iconTemplate(packageName)}
${isSparseMsix ? iconTemplate(packagedId) : ''}

[Run]
${runEntries.join('\n')}

[Code]
#define DesktopId "${innoAppId}"
#define NativeProcessor "${nativeProcessor}"
#define ShellClasses "${classesKey}"
#define ShellClass "${clsid}"
#define ShellVerb "${verbKey}"
#define PackageName "${packageName}"
#define InstallerVersion "${config.version}"
#define InstallerMode "${isSparseMsix ? (useDevelopmentRegistration ? 'manifest' : 'msix') : 'classic'}"
#define InstallChannel "${config.channel}"
const
  DesktopAppId = '{#DesktopId}';
  PackageVersion = '{#InstallerVersion}';
  PackageMode = '{#InstallerMode}';
  InstallChannel = '{#InstallChannel}';
  IdentityName = '{#PackageName}';
  PackagedAppUserModelId = '${packagedId}';
  ShellArchitecture = '${config.architecture}';
  StartShortcut = '${shortcutPath(environment.programs)}';
  DesktopShortcut = '${shortcutPath(environment.desktop)}';
  UninstallKey = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + DesktopAppId + '}_is1';

#include "${installerSources}diagnostics.iss"
#include "${installerSources}installed-files.iss"
#include "${installerSources}generations.iss"
#include "${installerSources}shell.iss"
#include "${installerSources}destination.iss"
#include "${installerSources}installation.iss"
#include "${installerSources}install-record.iss"
#include "${installerSources}activation.iss"
#include "${installerSources}integration.iss"
#include "${installerSources}shortcuts.iss"
#include "${installerSources}lifecycle.iss"
#include "${installerSources}wizard.iss"
`;
}
