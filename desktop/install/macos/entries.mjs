import { mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

const CHANNELS = new Set(['development', 'release']);
const ARCHITECTURES = new Set(['arm64', 'x64']);

export const MACOS_MIN_SYSTEM_VERSION = '13.0';
export const MACOS_SHARE_EXTENSION_NAME = 'WindShareShareExtension';
export const MACOS_SHARE_EXTENSION_PRINCIPAL_CLASS = 'WindShareShareViewController';
export const MACOS_SERVICE_SELECTOR = 'shareSelection';
export const MACOS_ICONSET_FILES = [
  'icon_16x16.png',
  'icon_16x16@2x.png',
  'icon_32x32.png',
  'icon_32x32@2x.png',
  'icon_128x128.png',
  'icon_128x128@2x.png',
  'icon_256x256.png',
  'icon_256x256@2x.png',
  'icon_512x512.png',
  'icon_512x512@2x.png',
];

// Predicate keeps the Share Extension scoped strictly to local files and folders
// (excluding plain text and web URLs) across both single-item and multi-item Finder selections.
export const MACOS_SHARE_EXTENSION_ACTIVATION_RULE =
  'SUBQUERY(extensionItems, $extensionItem, ' +
  'SUBQUERY($extensionItem.attachments, $attachment, ' +
  'ANY $attachment.registeredTypeIdentifiers UTI-CONFORMS-TO "public.file-url").@count > 0).@count > 0';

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
    swiftTarget: architecture === 'arm64'
      ? `arm64-apple-macos${MACOS_MIN_SYSTEM_VERSION}`
      : `x86_64-apple-macos${MACOS_MIN_SYSTEM_VERSION}`,
    bundleId,
    shareExtensionBundleId: `${bundleId}.ShareExtension`,
    appName: release ? 'WindShare.app' : 'WindShare Dev.app',
    bundleName: release ? 'WindShare' : 'WindShare Dev',
    displayNameEn: release ? 'WindShare' : 'WindShare (Dev)',
    displayNameZh: release ? 'WindShare' : 'WindShare (Dev)',
    actionLabelEn: release ? 'Share with WindShare' : 'Share with WindShare (Dev)',
    actionLabelZh: release ? '用 WindShare 分享' : '用 WindShare 分享 (Dev)',
    shareExtensionName: MACOS_SHARE_EXTENSION_NAME,
    shareExtensionBundleName: `${MACOS_SHARE_EXTENSION_NAME}.appex`,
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

export function quoteShellArg(value) {
  return `'${String(value).replaceAll("'", "'\\''")}'`;
}

export function appInfoPlist(id) {
  return [
    '<?xml version="1.0" encoding="UTF-8"?>',
    '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">',
    '<plist version="1.0">',
    '<dict>',
    '  <key>CFBundleDevelopmentRegion</key>',
    '  <string>en</string>',
    '  <key>CFBundleDisplayName</key>',
    `  <string>${xml(id.displayNameEn)}</string>`,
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
    '      <string>Viewer</string>',
    '      <key>LSHandlerRank</key>',
    '      <string>Alternate</string>',
    '      <key>LSItemContentTypes</key>',
    '      <array>',
    '        <string>public.item</string>',
    '        <string>public.folder</string>',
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
    `      <string>${MACOS_SERVICE_SELECTOR}</string>`,
    '      <key>NSPortName</key>',
    `      <string>${xml(id.bundleName)}</string>`,
    '      <key>NSRequiredContext</key>',
    '      <dict/>',
    '      <key>NSSendFileTypes</key>',
    '      <array>',
    '        <string>public.item</string>',
    '      </array>',
    '      <key>NSSendTypes</key>',
    '      <array>',
    '        <string>public.file-url</string>',
    '      </array>',
    '    </dict>',
    '  </array>',
    '</dict>',
    '</plist>',
    '',
  ].join('\n');
}

export function shareExtensionInfoPlist(id) {
  return [
    '<?xml version="1.0" encoding="UTF-8"?>',
    '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">',
    '<plist version="1.0">',
    '<dict>',
    '  <key>CFBundleDevelopmentRegion</key>',
    '  <string>en</string>',
    '  <key>CFBundleDisplayName</key>',
    `  <string>${xml(id.displayNameEn)}</string>`,
    '  <key>CFBundleExecutable</key>',
    `  <string>${xml(id.shareExtensionName)}</string>`,
    '  <key>CFBundleIdentifier</key>',
    `  <string>${xml(id.shareExtensionBundleId)}</string>`,
    '  <key>CFBundleInfoDictionaryVersion</key>',
    '  <string>6.0</string>',
    '  <key>CFBundleName</key>',
    `  <string>${xml(id.displayNameEn)}</string>`,
    '  <key>CFBundlePackageType</key>',
    '  <string>XPC!</string>',
    '  <key>CFBundleShortVersionString</key>',
    `  <string>${xml(id.version)}</string>`,
    '  <key>CFBundleVersion</key>',
    `  <string>${xml(id.bundleVersion)}</string>`,
    '  <key>LSMinimumSystemVersion</key>',
    `  <string>${xml(id.minSystemVersion)}</string>`,
    '  <key>WindShareHostBundleIdentifier</key>',
    `  <string>${xml(id.bundleId)}</string>`,
    '  <key>NSExtension</key>',
    '  <dict>',
    '    <key>NSExtensionAttributes</key>',
    '    <dict>',
    '      <key>NSExtensionActivationRule</key>',
    `      <string>${xml(MACOS_SHARE_EXTENSION_ACTIVATION_RULE)}</string>`,
    '    </dict>',
    '    <key>NSExtensionPointIdentifier</key>',
    '    <string>com.apple.share-services</string>',
    '    <key>NSExtensionPrincipalClass</key>',
    `    <string>${MACOS_SHARE_EXTENSION_PRINCIPAL_CLASS}</string>`,
    '  </dict>',
    '</dict>',
    '</plist>',
    '',
  ].join('\n');
}

export function shareExtensionEntitlements() {
  return [
    '<?xml version="1.0" encoding="UTF-8"?>',
    '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">',
    '<plist version="1.0">',
    '<dict>',
    '  <key>com.apple.security.app-sandbox</key>',
    '  <true/>',
    '</dict>',
    '</plist>',
    '',
  ].join('\n');
}

export function infoPlistStrings(id, locale) {
  const displayName = locale === 'zh-Hans' ? id.displayNameZh : id.displayNameEn;
  return [
    `"CFBundleDisplayName" = "${stringsEscape(displayName)}";`,
    `"CFBundleName" = "${stringsEscape(displayName)}";`,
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
  const envLines = [
    `CHANNEL=${quoteShellArg(id.channel)}`,
    `VERSION=${quoteShellArg(id.version)}`,
    `BUNDLE_ID=${quoteShellArg(id.bundleId)}`,
    `SHARE_EXTENSION_BUNDLE_ID=${quoteShellArg(id.shareExtensionBundleId)}`,
    `APP_NAME=${quoteShellArg(id.appName)}`,
    `SHARE_EXTENSION_BUNDLE_NAME=${quoteShellArg(id.shareExtensionBundleName)}`,
    `BIN_NAME=${quoteShellArg(id.binName)}`,
    '',
  ].join('\n');
  await writeFile(join(directory, 'install-meta.sh'), envLines);
}
