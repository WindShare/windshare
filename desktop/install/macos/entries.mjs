import { chmod, copyFile, mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

const CHANNELS = new Set(['development', 'release']);
const ARCHITECTURES = new Set(['arm64', 'x64']);

export const MACOS_MIN_SYSTEM_VERSION = '13.0';
export const MACOS_SERVICE_SELECTOR = 'shareSelection';
export const MACOS_DOCUMENT_TYPE_ROLE = 'Viewer';
export const MACOS_DOCUMENT_HANDLER_RANK = 'None';
export const MACOS_DOCUMENT_CONTENT_TYPES = Object.freeze(['public.item', 'public.folder']);
export const MACOS_SERVICE_SEND_FILE_TYPES = Object.freeze(['public.item']);
export const MACOS_SERVICE_SEND_TYPES = Object.freeze(['public.file-url']);

export function macosIdentity({ channel = 'development', version, architecture = 'arm64' } = {}) {
  if (!CHANNELS.has(channel)) throw new Error('Unknown installation channel');
  if (!ARCHITECTURES.has(architecture)) throw new Error('Unsupported macOS architecture');
  if (channel === 'release' && !version) {
    throw new Error('Release packaging requires an explicit package version');
  }
  const { shortVersion, bundleVersion } = resolveVersions(version);
  const release = channel === 'release';
  const bundleId = release ? 'top.ourworld.WindShare' : 'top.ourworld.WindShare.Development';
  return {
    channel,
    version: shortVersion,
    bundleVersion,
    architecture,
    bundleId,
    appName: release ? 'WindShare.app' : 'WindShare Dev.app',
    bundleName: release ? 'WindShare' : 'WindShare Dev',
    actionLabelEn: release ? 'Share with WindShare' : 'Share with WindShare (Dev)',
    actionLabelZh: release ? '用 WindShare 分享' : '用 WindShare 分享 (Dev)',
    binName: release ? 'windshare' : 'windshare-dev',
    iconFile: 'WindShare.icns',
    minSystemVersion: MACOS_MIN_SYSTEM_VERSION,
  };
}

function resolveVersions(version) {
  if (!version) {
    const now = new Date();
    const days = Math.max(
      0,
      Math.floor(now.valueOf() / 86_400_000) - Math.floor(Date.UTC(2026, 0, 1) / 86_400_000),
    );
    const tick = Math.floor((now.valueOf() % 86_400_000) / 2000);
    return { shortVersion: `0.1.${days}`, bundleVersion: `0.1.${days}.${tick}` };
  }
  const clean = String(version).replace(/^v/u, '');
  if (!/^\d+\.\d+\.\d+(?:\.\d+)?$/u.test(clean)) {
    throw new Error('macOS package version must use numeric dot-separated components (X.Y.Z or X.Y.Z.W)');
  }
  const parts = clean.split('.');
  return {
    shortVersion: parts.slice(0, 3).join('.'),
    bundleVersion: clean,
  };
}

const xml = value => String(value)
  .replaceAll('&', '&amp;')
  .replaceAll('<', '&lt;')
  .replaceAll('>', '&gt;')
  .replaceAll('"', '&quot;')
  .replaceAll("'", '&apos;');

const stringsEscape = value => String(value)
  .replaceAll('\\', '\\\\')
  .replaceAll('"', '\\"')
  .replaceAll('\n', '\\n');

// Uses `CFBundleTypeRole = Viewer` + `LSHandlerRank = None` so Launch Services accepts
// Dock icon drops and explicit `open -a` invocations while keeping WindShare out of
// default double-click selection (including unclaimed extensions) and Finder's "Open With"
// candidate list (verified against Launch Services by
// `scripts/ci/macos/verify-launch-services.swift`). `public.folder` is declared explicitly
// alongside `public.item` so directory drops are not dependent on abstract-base UTI handling.
// Intentionally omits `CFBundleURLTypes` (no public URL scheme).
// App brand names are unlocalized across channels, so `CFBundleDisplayName`, `CFBundleName`,
// and `NSPortName` all derive from `id.bundleName` (matching the `.app` bundle stem).
export function appInfoPlist(id) {
  const documentContentTypeLines = MACOS_DOCUMENT_CONTENT_TYPES.map(
    uti => `        <string>${xml(uti)}</string>`,
  );
  const serviceSendFileTypeLines = MACOS_SERVICE_SEND_FILE_TYPES.map(
    uti => `        <string>${xml(uti)}</string>`,
  );
  const serviceSendTypeLines = MACOS_SERVICE_SEND_TYPES.map(
    uti => `        <string>${xml(uti)}</string>`,
  );
  return [
    '<?xml version="1.0" encoding="UTF-8"?>',
    '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">',
    '<plist version="1.0">',
    '<dict>',
    '  <key>CFBundleDevelopmentRegion</key>',
    '  <string>en</string>',
    '  <key>CFBundleDisplayName</key>',
    `  <string>${xml(id.bundleName)}</string>`,
    '  <key>CFBundleExecutable</key>',
    '  <string>windshare</string>',
    '  <key>CFBundleIconFile</key>',
    `  <string>${xml(id.iconFile)}</string>`,
    '  <key>CFBundleIdentifier</key>',
    `  <string>${xml(id.bundleId)}</string>`,
    '  <key>CFBundleInfoDictionaryVersion</key>',
    '  <string>6.0</string>',
    '  <key>CFBundleName</key>',
    `  <string>${xml(id.bundleName)}</string>`,
    '  <key>CFBundlePackageType</key>',
    '  <string>APPL</string>',
    '  <key>CFBundleShortVersionString</key>',
    `  <string>${xml(id.version)}</string>`,
    '  <key>CFBundleVersion</key>',
    `  <string>${xml(id.bundleVersion)}</string>`,
    '  <key>LSMinimumSystemVersion</key>',
    `  <string>${xml(id.minSystemVersion)}</string>`,
    '  <key>NSHighResolutionCapable</key>',
    '  <true/>',
    '  <key>NSSupportsAutomaticGraphicsSwitching</key>',
    '  <true/>',
    '  <key>CFBundleDocumentTypes</key>',
    '  <array>',
    '    <dict>',
    '      <key>CFBundleTypeName</key>',
    '      <string>Files and Folders</string>',
    '      <key>CFBundleTypeRole</key>',
    `      <string>${xml(MACOS_DOCUMENT_TYPE_ROLE)}</string>`,
    '      <key>LSHandlerRank</key>',
    `      <string>${xml(MACOS_DOCUMENT_HANDLER_RANK)}</string>`,
    '      <key>LSItemContentTypes</key>',
    '      <array>',
    ...documentContentTypeLines,
    '      </array>',
    '    </dict>',
    '  </array>',
    '  <key>NSServices</key>',
    '  <array>',
    '    <dict>',
    '      <key>NSMenuItem</key>',
    '      <dict>',
    '        <key>default</key>',
    `        <string>${xml(id.actionLabelEn)}</string>`,
    '      </dict>',
    '      <key>NSMessage</key>',
    `      <string>${xml(MACOS_SERVICE_SELECTOR)}</string>`,
    '      <key>NSPortName</key>',
    `      <string>${xml(id.bundleName)}</string>`,
    // Sharing uses WindShare's file permissions, which may exceed those of a sandboxed caller.
    '      <key>NSRestricted</key>',
    '      <true/>',
    '      <key>NSRequiredContext</key>',
    '      <dict/>',
    '      <key>NSSendFileTypes</key>',
    '      <array>',
    ...serviceSendFileTypeLines,
    '      </array>',
    '      <key>NSSendTypes</key>',
    '      <array>',
    ...serviceSendTypeLines,
    '      </array>',
    '    </dict>',
    '  </array>',
    '</dict>',
    '</plist>',
    '',
  ].join('\n');
}

export function servicesMenuStrings(id, locale) {
  const label = locale === 'zh-Hans' ? id.actionLabelZh : id.actionLabelEn;
  return `"${stringsEscape(id.actionLabelEn)}" = "${stringsEscape(label)}";\n`;
}

export async function writeMacosMeta(directory, id) {
  await mkdir(directory, { recursive: true });
  await writeFile(join(directory, 'identity.json'), JSON.stringify(id, null, 2) + '\n');
  // The installed copy gets its scope at install time. Neither file is executable shell input.
  const fields = [id.channel, id.version, id.bundleId, id.appName, id.binName, 'archive'];
  await writeFile(join(directory, 'install.meta'), fields.join('\n') + '\n');
}

export async function stageMacosInstaller(directory, id) {
  await writeMacosMeta(directory, id);
  for (const script of ['install.sh', 'uninstall.sh', 'installation.sh', 'recovery.sh', 'upgrade.sh']) {
    const destination = join(directory, script);
    await copyFile(new URL(script, import.meta.url), destination);
    await chmod(destination, 0o755);
  }
}
