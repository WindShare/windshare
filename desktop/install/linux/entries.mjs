import { chmod, copyFile, lstat, mkdir, readdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { LICENSE_FILES } from '../licenses.mjs';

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

// Readers decode the desktop string before parsing Exec, so encode in reverse order.
export function quoteDesktopArg(value) {
  return quoteExecArg(value)
    .replaceAll('\\', '\\\\')
    .replaceAll('\n', '\\n')
    .replaceAll('\r', '\\r')
    .replaceAll('\t', '\\t');
}

// Field code escaping (`%` -> `%%`) applies unconditionally, quoted or not.
function quoteExecArg(value) {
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
    // Nautilus can pass relative names even when the selection has no usable
    // local paths. Only a direct invocation may treat positional args as paths.
    'if [[ -v NAUTILUS_SCRIPT_SELECTED_URIS || -v NAUTILUS_SCRIPT_SELECTED_FILE_PATHS || -v NAUTILUS_SCRIPT_CURRENT_URI ]]; then',
    '  uris="${NAUTILUS_SCRIPT_SELECTED_URIS-}"',
    '  unset NAUTILUS_SCRIPT_SELECTED_URIS NAUTILUS_SCRIPT_SELECTED_FILE_PATHS NAUTILUS_SCRIPT_CURRENT_URI',
    `  exec ${exec} --nautilus-share "$uris"`,
    'fi',
    `exec ${exec} --file-manager-share "$@"`,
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

export function systemInstallShadowPaths(id) {
  return {
    appDir: `usr/lib/${id.installSubdir}`,
    executable: `usr/lib/${id.installSubdir}/windshare`,
    files: [
      `usr/bin/${id.binName}`,
      `usr/share/applications/${id.appId}.desktop`,
      `usr/share/kio/servicemenus/${id.serviceMenuName}`,
      `usr/share/kservices5/ServiceMenus/${id.serviceMenuName}`,
      `usr/share/nemo/actions/${id.nemoActionName}`,
      `usr/lib/${id.multiarch}/nautilus/extensions-4/${id.nautilusLibName}`,
      `usr/lib64/nautilus/extensions-4/${id.nautilusLibName}`,
      `usr/lib/nautilus/extensions-4/${id.nautilusLibName}`,
    ],
  };
}

// Pure POSIX `sh` shadowing check shared by `.deb` `postinst` and `install.sh --system`.
// Runs in a subshell so helper variables never leak without relying on non-POSIX `local`,
// and never mutates `$HOME` or uses `eval`.
export function warnShadowingUserInstallSh(id) {
  const shadow = userInstallShadowPaths(id);
  const quotedFiles = shadow.files.map(file => `        ${quoteShellArg(file)}`).join(' \\\n');
  return [
    'warn_shadowing_user_install() {',
    '  (',
    '    case "${SUDO_USER:-}" in',
    '      ""|root|-*|*:*|*/*) exit 0 ;;',
    '    esac',
    '    user_home=""',
    '    if command -v getent >/dev/null 2>&1; then',
    '      user_home="$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6 || true)"',
    '    fi',
    '    if [ -z "$user_home" ] && [ -r /etc/passwd ] && command -v awk >/dev/null 2>&1; then',
    '      user_home="$(awk -F: \'$1 == ENVIRON["SUDO_USER"] { print $6; exit }\' /etc/passwd 2>/dev/null || true)"',
    '    fi',
    '    if [ -z "$user_home" ] || [ ! -d "$user_home" ]; then',
    '      exit 0',
    '    fi',
    '    user_home="${user_home%/}"',
    `    user_app_dir="\${user_home}/"${quoteShellArg(shadow.appDir)}`,
    '    shadowed=0',
    '    if [ -d "$user_app_dir" ]; then',
    '      shadowed=1',
    '    else',
    '      for rel_file in \\',
    `${quotedFiles}; do`,
    '        if [ -e "${user_home}/${rel_file}" ] || [ -L "${user_home}/${rel_file}" ]; then',
    '          shadowed=1',
    '          break',
    '        fi',
    '      done',
    '    fi',
    '    if [ "$shadowed" -eq 1 ]; then',
    `      printf '%s\\n' "Warning: a current-user WindShare (${id.channel}) installation exists for \${SUDO_USER} and will shadow the system install." >&2`,
    '      if [ -x "${user_app_dir}/uninstall.sh" ]; then',
    '        printf \'%s\\n\' "Run \'${user_app_dir}/uninstall.sh --user\' (as ${SUDO_USER}) to remove duplicate menus and stale desktop entries." >&2',
    '      else',
    '        printf \'%s\\n\' "Remove stale WindShare entries under \'${user_home}/.local/share\' (as ${SUDO_USER}) to avoid duplicate menus or shadowed launchers." >&2',
    '      fi',
    '    fi',
    '  )',
    '}',
  ].join('\n');
}

// Pure POSIX `sh` reverse read-only check for `install.sh --user`: warns when a
// matching-channel system install already exists and will be shadowed by user entries.
// Optional `[system_root]` isolates tests; optional `[extra_nautilus_ext]` covers custom
// `pkg-config` extension directories.
export function warnShadowingSystemInstallSh(id) {
  const userShadow = userInstallShadowPaths(id);
  const systemShadow = systemInstallShadowPaths(id);
  const quotedFiles = systemShadow.files.map(file => `        ${quoteShellArg(file)}`).join(' \\\n');
  return [
    'warn_shadowing_system_install() {',
    '  (',
    '    sys_root="${1:-}"',
    '    sys_root="${sys_root%/}"',
    '    extra_nautilus_ext="${2:-}"',
    `    sys_app_dir="\${sys_root}/"${quoteShellArg(systemShadow.appDir)}`,
    `    sys_exec="\${sys_root}/"${quoteShellArg(systemShadow.executable)}`,
    '    shadowed=0',
    '    if [ -e "$sys_exec" ] || [ -L "$sys_exec" ] || [ -x "${sys_app_dir}/uninstall.sh" ]; then',
    '      shadowed=1',
    '    elif [ -n "$extra_nautilus_ext" ] && { [ -e "$extra_nautilus_ext" ] || [ -L "$extra_nautilus_ext" ]; }; then',
    '      shadowed=1',
    '    else',
    '      for rel_file in \\',
    `${quotedFiles}; do`,
    '        if [ -e "${sys_root}/${rel_file}" ] || [ -L "${sys_root}/${rel_file}" ]; then',
    '          shadowed=1',
    '          break',
    '        fi',
    '      done',
    '    fi',
    '    if [ "$shadowed" -eq 1 ]; then',
    '      user_home="${HOME:-}"',
    '      user_home="${user_home%/}"',
    '      if [ -n "$user_home" ]; then',
    `        user_uninstall="\${user_home}/"${quoteShellArg(`${userShadow.appDir}/uninstall.sh`)}`,
    '      else',
    `        user_uninstall=${quoteShellArg(`~/${userShadow.appDir}/uninstall.sh`)}`,
    '      fi',
    `      printf '%s\\n' "Warning: a system-wide WindShare (${id.channel}) installation exists and will be shadowed by this user install (desktop entries and file-manager menus)." >&2`,
    '      if [ -x "${sys_app_dir}/uninstall.sh" ]; then',
    `        printf '%s\\n' "Run 'sudo /usr/lib/${id.installSubdir}/uninstall.sh --system' (or '\${user_uninstall} --user') to avoid split binaries or shadowed menus." >&2`,
    '      else',
    `        printf '%s\\n' "Remove the system package (e.g. 'sudo apt remove ${id.packageName}') or run '\${user_uninstall} --user' to avoid split binaries or shadowed menus." >&2`,
    '      fi',
    '    fi',
    '  )',
    '}',
  ].join('\n');
}

export function shadowCheckScript(id) {
  return [
    '# Generated by desktop/install/linux/entries.mjs (POSIX sh compatible).',
    warnShadowingUserInstallSh(id),
    '',
    warnShadowingSystemInstallSh(id),
    '',
  ].join('\n');
}

// Apply deterministic 0755/0644 modes across a staged directory tree without following symlinks.
export async function normalizeDirectoryPermissions(root, executables) {
  await chmod(root, 0o755);
  const walk = async directory => {
    const entries = await readdir(directory);
    for (const entry of entries) {
      const fullPath = join(directory, entry);
      const stats = await lstat(fullPath);
      if (stats.isSymbolicLink()) continue;
      if (stats.isDirectory()) {
        await chmod(fullPath, 0o755);
        await walk(fullPath);
      } else {
        await chmod(fullPath, executables.has(fullPath) ? 0o755 : 0o644);
      }
    }
  };
  await walk(root);
}

export async function stageLinuxInstaller(directory, id) {
  await writeLinuxMeta(directory, id);
  await writeLinuxTemplates(directory, id);
  for (const [script, mode] of [
    ['install.sh', 0o755],
    ['installation.sh', 0o644],
    ['uninstall.sh', 0o755],
    ['thunar-uca.py', 0o755],
  ]) {
    const destination = join(directory, script);
    await copyFile(new URL(script, import.meta.url), destination);
    await chmod(destination, mode);
  }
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
    `LICENSE_FILES=(${LICENSE_FILES.map(quoteShellArg).join(' ')})`,
    '',
  ].join('\n');
  await writeFile(join(directory, 'install-meta.sh'), envLines);
}

// Render templates and shared POSIX helpers once from `entries.mjs` so `install.sh`
// and `.deb` share a single source of truth for desktop entries, menus, scripts, and shadow checks.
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
  await writeFile(
    join(templatesDir, 'shadow-check.sh'),
    shadowCheckScript(id),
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
