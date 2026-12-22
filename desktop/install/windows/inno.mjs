import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { payloadBinaries } from './build/payload.mjs';
import { firewallCommands, firewallExit, preservedBlockFlag } from './firewall/command.mjs';
import { packagedAppUserModelId } from './metadata.mjs';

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
    firewall: {
      ...firewallCommands(), silent: 'WizardSilent()', uninstallSilent: 'UninstallSilent()',
      confirmRemoval: 'ConfirmFirewallRemoval()',
    },
  };
}

const assetList = 'resources.resfiles';
const assetPattern = 'Assets\\*.png';

function payloadSources(kind) {
  const files = [...payloadBinaries, 'windshare.ico'];
  if (kind !== 'classic') {
    files.push('resources.pri', 'register-identity.ps1', 'identity\\identity.json',
      kind === 'msix' ? 'identity.msix' : 'identity\\AppxManifest.xml', assetList, assetPattern);
  }
  return files;
}

// Hash the final staged bytes once at build time. Recovery uses the same
// package order, including MakePRI's asset order, independent of directory order.
function payloadDigest(sources, read) {
  const digest = createHash('sha256');
  function include(name, bytes) {
    const hash = createHash('sha256').update(bytes).digest('hex');
    digest.update(name + ':' + hash + '\n', 'utf16le');
  }
  for (const name of sources) {
    if (name === assetPattern) continue;
    const bytes = read(name);
    include(name, bytes);
    if (name === assetList) {
      for (const asset of bytes.toString('utf8').replace(/^\uFEFF/u, '').trimEnd().split(/\r?\n/u)) {
        if (!/^Assets\\[^\\/:]+\.png$/u.test(asset)) throw new Error('Invalid Windows payload asset');
        include(asset, read(asset));
      }
    }
  }
  return digest.digest('hex');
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
  signTool = null,
  readPayload = name => readFileSync(join(stagingDir, name)),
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
  const isSparseMsix = config.payloadKind !== 'classic';
  const contextMenuMessage = isSparseMsix ? 'ExplorerAndShare' : 'ExplorerMenu';

  const payload = payloadSources(config.payloadKind);
  const files = [
    `Source: "${escapedStaging}\\identity\\desktop.id"; DestDir: "{app}"; Flags: ignoreversion`,
    // Setup retires generations separately from Inno's append-only uninstall log.
    ...payload.map(name => {
      const subdir = name.includes('\\') ? '\\' + name.split('\\')[0] : '';
      return `Source: "${escapedStaging}\\${name}"; DestDir: "{code:CandidateDir}${subdir}"; Flags: ignoreversion uninsneveruninstall`;
    }),
    `Source: "${escapedStaging}\\LICENSE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\NOTICE"; DestDir: "{app}"; Flags: ignoreversion`,
    `Source: "${escapedStaging}\\THIRD_PARTY_LICENSES\\*"; DestDir: "{app}\\THIRD_PARTY_LICENSES"; Flags: ignoreversion recursesubdirs createallsubdirs`,
    `Source: "${escapedStaging}\\README.txt"; DestDir: "{app}"; Flags: ignoreversion`,
  ];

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
${signTool ? `SignTool=${assertInnoSafe(signTool, 'signTool')}
SignedUninstaller=yes
CreateUninstallRegKey=PrepareUninstallRegistration` : ''}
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
CloseApplications=no
RestartApplications=no
ShowLanguageDialog=no
UsePreviousLanguage=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"
Name: "chinesesimplified"; MessagesFile: "${chineseMessages}"
#define DesktopName "${displayName}"
#define ChannelSuffix "${config.channel === 'development' ? ' (Dev)' : ''}"
${isSparseMsix ? '#define SparsePackage' : ''}
#include "${installerSources}messages.iss"

[Tasks]
Name: "contextmenu"; Description: "{cm:${contextMenuMessage}}"; Check: CanOfferContextMenu
Name: "firewall"; Description: "{cm:AddFirewallRules}"; Flags: unchecked
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; Flags: unchecked

[Files]
${files.map(entry => entry + '; BeforeInstall: BeginExtractFile; AfterInstall: EndExtractFile').join('\n')}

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
#define InstallerMode "${config.payloadKind}"
#define FirewallSilent "${assertInnoSafe(environment.firewall.silent, 'firewall interaction')}"
#define FirewallUninstallSilent "${assertInnoSafe(environment.firewall.uninstallSilent, 'firewall uninstall interaction')}"
#define FirewallConfirmRemoval "${assertInnoSafe(environment.firewall.confirmRemoval, 'firewall removal consent')}"
#define InstallChannel "${config.channel}"
const
  DesktopAppId = '{#DesktopId}';
  FirewallAddCommand = '${assertInnoSafe(environment.firewall.add, 'add firewall rules')}';
  FirewallInspectCommand = '${assertInnoSafe(environment.firewall.inspect, 'inspect firewall rules')}';
  FirewallRemoveCommand = '${assertInnoSafe(environment.firewall.remove, 'remove firewall rules')}';
  FirewallUnchangedExit = ${firewallExit.unchanged};
  FirewallPreservedExit = ${firewallExit.preserved};
  FirewallPreservedBlockFlag = ${preservedBlockFlag};
  FirewallPartialExit = ${firewallExit.partial};
  FirewallUnknownExit = ${firewallExit.unknown};
  FirewallAbsentExit = ${firewallExit.absent};
  PackageVersion = '{#InstallerVersion}';
  PackageMode = '{#InstallerMode}';
  PackageDigest = '${payloadDigest(payload, readPayload)}';
  InstallChannel = '{#InstallChannel}';
  IdentityName = '{#PackageName}';
  PackagedAppUserModelId = '${packagedId}';
  ShellArchitecture = '${config.architecture}';
  StartShortcut = '${shortcutPath(environment.programs)}';
  DesktopShortcut = '${shortcutPath(environment.desktop)}';
  UninstallKey = 'Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\{' + DesktopAppId + '}_is1';

#include "${installerSources}diagnostics.iss"
#include "${installerSources}installed-files.iss"
#include "${installerSources}contract/generation.iss"
#include "${installerSources}generations.iss"
#include "${installerSources}shell.iss"
#include "${installerSources}destination.iss"
#include "${installerSources}recovery/retirement.iss"
#include "${installerSources}installation.iss"
#include "${installerSources}install-record.iss"
#include "${installerSources}recovery/extraction.iss"
#include "${installerSources}recovery/rebuild.iss"
#include "${installerSources}recovery/attempt.iss"
#include "${installerSources}recovery/launcher.iss"
#include "${installerSources}activation.iss"
#include "${installerSources}integration.iss"
#include "${installerSources}shortcuts.iss"
#include "${installerSources}firewall/setup.iss"
#include "${installerSources}lifecycle.iss"
#include "${installerSources}wizard.iss"
`;
}
