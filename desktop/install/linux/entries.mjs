import { chmod, mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

const CHANNELS = new Set(['development', 'release']);
const ARCHITECTURES = new Set(['x64', 'arm64']);
// Must match the raster sizes rendered by `windshare-shell/examples/package_assets.rs`.
export const LINUX_ICON_SIZES = ['16x16', '24x24', '32x32', '48x48', '128x128', '256x256'];

// Restrict Dolphin's `%F` service menu to local-backed KIO schemes so remote
// URLs (`sftp://`, `smb://`, etc.) never trigger blocking `kio-fuse` mounts or
// `kioexec` temp copies that disappear once our single-instance handoff exits.
// Keep `recentlyused` and `desktop` because KDE's KFileItemActions matches on
// `item.url().scheme()` rather than `targetUrl()`, while both views resolve to
// local `file://` targets (Dolphin Recent Files and Plasma 5 FolderView).
export const DOLPHIN_LOCAL_PROTOCOLS = 'file,recentlyused,desktop';

export const EXEC_DESKTOP_PLACEHOLDER = '@WINDSHARE_EXEC@';
export const EXEC_SHELL_PLACEHOLDER = '@WINDSHARE_EXEC_SH@';

export function linuxIdentity({ channel = 'development', version, architecture = 'x64' } = {}) {
  if (!CHANNELS.has(channel)) throw new Error('Unknown installation channel');
  if (!ARCHITECTURES.has(architecture)) throw new Error('Unsupported Linux architecture');
  if (channel === 'release' && !version) {
    throw new Error('Release packaging requires an explicit package version');
  }
  const resolvedVersion = version ?? defaultDevVersion();
  if (!/^[0-9][0-9A-Za-z.+~-]*$/u.test(resolvedVersion)) {
    throw new Error('Linux package version must match Debian version syntax');
  }
  const release = channel === 'release';
  return {
    channel,
    version: resolvedVersion,
    architecture,
    debArchitecture: architecture === 'arm64' ? 'arm64' : 'amd64',
    multiarch: architecture === 'arm64' ? 'aarch64-linux-gnu' : 'x86_64-linux-gnu',
    appId: release ? 'top.ourworld.WindShare' : 'top.ourworld.WindShare.Development',
    packageName: release ? 'windshare-desktop' : 'windshare-desktop-dev',
    installSubdir: release ? 'windshare' : 'windshare-dev',
    binName: release ? 'windshare' : 'windshare-dev',
    nautilusLibName: release ? 'libwindshare-nautilus.so' : 'libwindshare-nautilus-dev.so',
    serviceMenuName: release ? 'windshare-servicemenu.desktop' : 'windshare-dev-servicemenu.desktop',
    nemoActionName: release ? 'windshare.nemo_action' : 'windshare-dev.nemo_action',
    scriptName: release ? 'Share with WindShare' : 'Share with WindShare (Dev)',
    displayName: release ? 'WindShare' : 'WindShare (Dev)',
    actionLabelEn: release ? 'Share with WindShare' : 'Share with WindShare (Dev)',
    actionLabelZh: release ? '用 WindShare 分享' : '用 WindShare 分享 (Dev)',
    thunarUniqueId: release ? 'windshare-share-selection' : 'windshare-dev-share-selection',
  };
}

function defaultDevVersion() {
  const now = new Date();
  const days = Math.floor(now.valueOf() / 86_400_000) - Math.floor(Date.UTC(2026, 0, 1) / 86_400_000);
  const tick = Math.floor((now.valueOf() % 86_400_000) / 2000);
  return `0.1.${Math.max(0, days)}.${tick}`;
}

// Desktop Entry Specification Exec quoting for path arguments.
// Field code escaping (`%` -> `%%`) applies unconditionally, quoted or not.
export function quoteDesktopArg(value) {
  const percentEscaped = value.replaceAll('%', '%%');
  if (!/[\s"'`\\$<>~|&;*?#()]/u.test(percentEscaped)) return percentEscaped;
  const escaped = percentEscaped
    .replaceAll('\\', '\\\\')
    .replaceAll('"', '\\"')
    .replaceAll('$', '\\$')
    .replaceAll('`', '\\`');
  return `"${escaped}"`;
}

export function quoteShellArg(value) {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

export function desktopEntry(id, executablePath, { prequoted = false } = {}) {
  const exec = prequoted ? executablePath : quoteDesktopArg(executablePath);
  return [
    '[Desktop Entry]',
    'Type=Application',
    `Name=${id.displayName}`,
    `Name[zh_CN]=${id.displayName}`,
    'Comment=Instant end-to-end encrypted file and folder sharing',
    'Comment[zh_CN]=端到端加密即时文件与文件夹分享',
    `Exec=${exec}`,
    `Icon=${id.appId}`,
    'Terminal=false',
    'StartupNotify=true',
    `StartupWMClass=${id.appId}`,
    'Categories=Network;FileTransfer;Utility;',
    '',
  ].join('\n');
}

export function dolphinServiceMenu(id, executablePath, { prequoted = false, plasma5 = false } = {}) {
  const exec = prequoted ? executablePath : quoteDesktopArg(executablePath);
  const header = [
    '[Desktop Entry]',
    'Type=Service',
    // KDE Plasma 5 requires `X-KDE-ServiceTypes=KonqPopupMenu/Plugin`; Plasma 6
    // deprecates it and discovers menus directly under `kio/servicemenus`.
    ...(plasma5 ? ['X-KDE-ServiceTypes=KonqPopupMenu/Plugin'] : []),
    'MimeType=all/allfiles;inode/directory;',
    `X-KDE-Protocols=${DOLPHIN_LOCAL_PROTOCOLS}`,
    'Actions=ShareWithWindShare;',
    'X-KDE-Priority=TopLevel',
  ];
  return [
    ...header,
    '',
    '[Desktop Action ShareWithWindShare]',
    `Name=${id.actionLabelEn}`,
    `Name[zh_CN]=${id.actionLabelZh}`,
    `Icon=${id.appId}`,
    `Exec=${exec} --file-manager-share %F`,
    '',
  ].join('\n');
}

export function nemoAction(id, executablePath, { prequoted = false } = {}) {
  const exec = prequoted ? executablePath : quoteDesktopArg(executablePath);
  return [
    '[Nemo Action]',
    'Active=true',
    `Name=${id.actionLabelEn}`,
    `Name[zh_CN]=${id.actionLabelZh}`,
    `Icon-Name=${id.appId}`,
    'Selection=any',
    'Extensions=any;',
    // Nemo does not quote `%F` paths by default; without `Quote=double`, paths
    // containing spaces split into invalid arguments.
    'Quote=double',
    `Exec=${exec} --file-manager-share %F`,
    '',
  ].join('\n');
}

export function nautilusScript(_id, executablePath, { prequoted = false } = {}) {
  const exec = prequoted ? executablePath : quoteShellArg(executablePath);
  return [
    '#!/usr/bin/env bash',
    'set -euo pipefail',
    'paths=()',
    'if [[ -n "${NAUTILUS_SCRIPT_SELECTED_FILE_PATHS:-}" ]]; then',
    '  while IFS= read -r line; do',
    '    [[ -n "$line" ]] && paths+=("$line")',
    '  done <<< "$NAUTILUS_SCRIPT_SELECTED_FILE_PATHS"',
    'elif [[ "$#" -gt 0 ]]; then',
    '  paths=("$@")',
    'fi',
    'if [[ "${#paths[@]}" -eq 0 ]]; then',
    '  msg="One or more selected items are not local files or folders. Please select local files or folders and try again."',
    '  if command -v zenity >/dev/null 2>&1; then',
    '    zenity --error --no-wrap --no-markup --title=WindShare "--text=$msg" >/dev/null 2>&1 || true',
    '  elif command -v kdialog >/dev/null 2>&1; then',
    '    kdialog --title=WindShare "--error=$msg" >/dev/null 2>&1 || true',
    '  elif command -v notify-send >/dev/null 2>&1; then',
    '    notify-send -u critical -- WindShare "$msg" >/dev/null 2>&1 || true',
    '  else',
    '    printf "windshare: %s\\n" "$msg" >&2',
    '  fi',
    '  exit 1',
    'fi',
    `exec ${exec} --file-manager-share "\${paths[@]}"`,
    '',
  ].join('\n');
}

export function userInstallShadowPaths(id) {
  return {
    appDir: `.local/lib/windshare/${id.channel}`,
    files: [
      `.local/share/applications/${id.appId}.desktop`,
      `.local/share/kio/servicemenus/${id.serviceMenuName}`,
      `.local/share/kservices5/ServiceMenus/${id.serviceMenuName}`,
      `.local/share/nemo/actions/${id.nemoActionName}`,
      `.local/share/nautilus/scripts/${id.scriptName}`,
    ],
  };
}

export async function writeLinuxMeta(directory, id) {
  await mkdir(directory, { recursive: true });
  await writeFile(join(directory, 'identity.json'), JSON.stringify(id, null, 2) + '\n');
  const envLines = [
    `CHANNEL=${quoteShellArg(id.channel)}`,
    `VERSION=${quoteShellArg(id.version)}`,
    `APP_ID=${quoteShellArg(id.appId)}`,
    `PACKAGE_NAME=${quoteShellArg(id.packageName)}`,
    `INSTALL_SUBDIR=${quoteShellArg(id.installSubdir)}`,
    `BIN_NAME=${quoteShellArg(id.binName)}`,
    `NAUTILUS_LIB_NAME=${quoteShellArg(id.nautilusLibName)}`,
    `SERVICE_MENU_NAME=${quoteShellArg(id.serviceMenuName)}`,
    `NEMO_ACTION_NAME=${quoteShellArg(id.nemoActionName)}`,
    `SCRIPT_NAME=${quoteShellArg(id.scriptName)}`,
    `DISPLAY_NAME=${quoteShellArg(id.displayName)}`,
    `ACTION_LABEL_EN=${quoteShellArg(id.actionLabelEn)}`,
    `ACTION_LABEL_ZH=${quoteShellArg(id.actionLabelZh)}`,
    `THUNAR_UNIQUE_ID=${quoteShellArg(id.thunarUniqueId)}`,
    `MULTIARCH=${quoteShellArg(id.multiarch)}`,
    `ICON_SIZES=(${LINUX_ICON_SIZES.map(quoteShellArg).join(' ')})`,
    '',
  ].join('\n');
  await writeFile(join(directory, 'install-meta.sh'), envLines);
}

// Render templates once from `entries.mjs` so `install.sh` and `.deb` share a
// single source of truth for desktop entries, service menus, Nemo actions, and scripts.
export async function writeLinuxTemplates(directory, id) {
  const templatesDir = join(directory, 'templates');
  await mkdir(templatesDir, { recursive: true });
  await writeFile(
    join(templatesDir, 'app.desktop.in'),
    desktopEntry(id, EXEC_DESKTOP_PLACEHOLDER, { prequoted: true }),
  );
  await writeFile(
    join(templatesDir, 'dolphin-kf6.desktop.in'),
    dolphinServiceMenu(id, EXEC_DESKTOP_PLACEHOLDER, { prequoted: true, plasma5: false }),
  );
  await writeFile(
    join(templatesDir, 'dolphin-kf5.desktop.in'),
    dolphinServiceMenu(id, EXEC_DESKTOP_PLACEHOLDER, { prequoted: true, plasma5: true }),
  );
  await writeFile(
    join(templatesDir, 'nemo.nemo_action.in'),
    nemoAction(id, EXEC_DESKTOP_PLACEHOLDER, { prequoted: true }),
  );
  await writeFile(
    join(templatesDir, 'nautilus-script.sh.in'),
    nautilusScript(id, EXEC_SHELL_PLACEHOLDER, { prequoted: true }),
  );
}

export async function writeDesktopIntegrationFiles(shareDir, id, executablePath, { includeScript = false } = {}) {
  const appsDir = join(shareDir, 'applications');
  const kioDir = join(shareDir, 'kio', 'servicemenus');
  const kservices5Dir = join(shareDir, 'kservices5', 'ServiceMenus');
  const nemoDir = join(shareDir, 'nemo', 'actions');
  await Promise.all([
    mkdir(appsDir, { recursive: true }),
    mkdir(kioDir, { recursive: true }),
    mkdir(kservices5Dir, { recursive: true }),
    mkdir(nemoDir, { recursive: true }),
  ]);
  await writeFile(join(appsDir, `${id.appId}.desktop`), desktopEntry(id, executablePath));
  await writeFile(join(kioDir, id.serviceMenuName), dolphinServiceMenu(id, executablePath, { plasma5: false }));
  await writeFile(join(kservices5Dir, id.serviceMenuName), dolphinServiceMenu(id, executablePath, { plasma5: true }));
  await writeFile(join(nemoDir, id.nemoActionName), nemoAction(id, executablePath));
  if (includeScript) {
    const scriptsDir = join(shareDir, 'nautilus', 'scripts');
    await mkdir(scriptsDir, { recursive: true });
    const scriptPath = join(scriptsDir, id.scriptName);
    await writeFile(scriptPath, nautilusScript(id, executablePath));
    await chmod(scriptPath, 0o755);
  }
}
