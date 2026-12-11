import { chmod, copyFile, cp, lstat, mkdir, mkdtemp, readdir, rm, symlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { quoteShellArg, userInstallShadowPaths, writeDesktopIntegrationFiles } from './entries.mjs';

// Complete fallback matching `gpui-pre-linux` (Wayland + X11 + font-kit + Vulkan)
// used when `dpkg-shlibdeps` is unavailable on the packaging host.
export const FALLBACK_DEB_DEPENDS = [
  'libc6',
  'libgcc-s1',
  'libvulkan1',
  'libfontconfig1',
  'libfreetype6',
  'libxkbcommon0',
  'libxkbcommon-x11-0',
  'libxcb1',
].join(', ');

export function hasDpkgDeb() {
  const result = spawnSync('dpkg-deb', ['--version'], { stdio: 'ignore' });
  return !result.error && result.status === 0;
}

export function parseShlibDeps(stdout) {
  for (const line of stdout.split(/\r?\n/u)) {
    if (line.startsWith('shlibs:Depends=')) {
      const value = line.slice('shlibs:Depends='.length).trim();
      if (value) return value;
    }
  }
  return null;
}

function detectMultiarch(fallback) {
  const result = spawnSync('dpkg-architecture', ['-qDEB_HOST_MULTIARCH'], { encoding: 'utf8' });
  if (!result.error && result.status === 0) {
    const value = result.stdout.trim();
    if (value) return value;
  }
  return fallback;
}

async function resolveDebDepends(workDir, binaries, id) {
  const debianDir = join(workDir, 'debian');
  await mkdir(debianDir, { recursive: true });
  await writeFile(join(debianDir, 'control'), [
    `Source: ${id.packageName}`,
    'Section: net',
    'Priority: optional',
    'Maintainer: WindShare <dev@ourworld.top>',
    '',
    `Package: ${id.packageName}`,
    `Architecture: ${id.debArchitecture}`,
    '',
  ].join('\n'));
  const args = ['-O', ...binaries.flatMap(binary => ['-e', binary])];
  const result = spawnSync('dpkg-shlibdeps', args, { cwd: workDir, encoding: 'utf8' });
  if (!result.error && result.status === 0) {
    const parsed = parseShlibDeps(result.stdout);
    if (parsed) {
      // `libvulkan1` is dlopen'd by wgpu/ash rather than DT_NEEDED, so ensure it stays listed.
      return /\blibvulkan1\b/u.test(parsed) ? parsed : `${parsed}, libvulkan1`;
    }
  }
  return FALLBACK_DEB_DEPENDS;
}

async function normalizeDebPermissions(root, executables) {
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

export function debPostinstScript(id) {
  const shadow = userInstallShadowPaths(id);
  const quotedFiles = shadow.files.map(file => `      ${quoteShellArg(file)}`).join(' \\\n');
  return [
    '#!/bin/sh',
    'set -e',
    'if command -v update-desktop-database >/dev/null 2>&1; then',
    '  update-desktop-database -q /usr/share/applications || true',
    'fi',
    'if command -v gtk-update-icon-cache >/dev/null 2>&1; then',
    '  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true',
    'fi',
    // Read-only shadowing check for `sudo apt`/`sudo dpkg`: user-level XDG entries
    // under `$HOME/.local/share` outrank `/usr/share` and keep stale binaries active.
    // Never mutate `$HOME` or use `eval` inside a root maintainer script.
    'warn_shadowing_user_install() {',
    '  case "${SUDO_USER:-}" in',
    '    ""|root|-*|*:*|*/*) return 0 ;;',
    '  esac',
    '  user_home=""',
    '  if command -v getent >/dev/null 2>&1; then',
    '    user_home="$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6 || true)"',
    '  fi',
    '  if [ -z "$user_home" ] && [ -r /etc/passwd ] && command -v awk >/dev/null 2>&1; then',
    '    user_home="$(awk -F: \'$1 == ENVIRON["SUDO_USER"] { print $6; exit }\' /etc/passwd 2>/dev/null || true)"',
    '  fi',
    '  if [ -z "$user_home" ] || [ ! -d "$user_home" ]; then',
    '    return 0',
    '  fi',
    '  user_home="${user_home%/}"',
    `  user_app_dir="\${user_home}/"${quoteShellArg(shadow.appDir)}`,
    '  shadowed=0',
    '  if [ -d "$user_app_dir" ]; then',
    '    shadowed=1',
    '  else',
    '    for rel_file in \\',
    `${quotedFiles}; do`,
    '      if [ -e "${user_home}/${rel_file}" ] || [ -L "${user_home}/${rel_file}" ]; then',
    '        shadowed=1',
    '        break',
    '      fi',
    '    done',
    '  fi',
    '  if [ "$shadowed" -eq 1 ]; then',
    `    printf '%s\\n' "Warning: a current-user WindShare (${id.channel}) installation exists for \${SUDO_USER} and will shadow the system install." >&2`,
    '    if [ -x "${user_app_dir}/uninstall.sh" ]; then',
    '      printf \'%s\\n\' "Run \'${user_app_dir}/uninstall.sh --user\' (as ${SUDO_USER}) to remove duplicate menus and stale desktop entries." >&2',
    '    else',
    '      printf \'%s\\n\' "Remove stale WindShare entries under \'${user_home}/.local/share\' (as ${SUDO_USER}) to avoid duplicate menus or shadowed launchers." >&2',
    '    fi',
    '  fi',
    '}',
    'if [ "$1" = "configure" ]; then',
    '  echo "WindShare installed. If GNOME Files (Nautilus 43+) is running, run \'nautilus -q\' to load the new context menu."',
    '  warn_shadowing_user_install || true',
    'fi',
    '',
  ].join('\n');
}

export async function buildDebPackage({ staging, outputDir, id }) {
  const debRoot = await mkdtemp(join(outputDir, 'deb-'));
  const shlibWork = await mkdtemp(join(outputDir, 'shlibs-'));
  try {
    const multiarch = detectMultiarch(id.multiarch);
    const appDir = join(debRoot, 'usr', 'lib', id.installSubdir);
    const binDir = join(debRoot, 'usr', 'bin');
    const nautilusExtDir = join(debRoot, 'usr', 'lib', multiarch, 'nautilus', 'extensions-4');
    const shareDir = join(debRoot, 'usr', 'share');
    const debianDir = join(debRoot, 'DEBIAN');
    await Promise.all([
      mkdir(appDir, { recursive: true }),
      mkdir(binDir, { recursive: true }),
      mkdir(nautilusExtDir, { recursive: true }),
      mkdir(shareDir, { recursive: true }),
      mkdir(debianDir, { recursive: true }),
    ]);

    for (const file of ['windshare', 'libwindshare_host.so', 'libwindshare_shell.so', 'LICENSE', 'README.txt']) {
      await copyFile(join(staging, file), join(appDir, file));
    }
    const elfBinaries = [
      join(appDir, 'windshare'),
      join(appDir, 'libwindshare_host.so'),
      join(appDir, 'libwindshare_shell.so'),
    ];
    for (const binary of elfBinaries) {
      await chmod(binary, 0o755);
    }

    // Relative symlinks keep the package relocatable and allow libwindshare_shell.so
    // to locate its matching sibling `windshare` executable via `canonicalize`.
    await symlink(`../lib/${id.installSubdir}/windshare`, join(binDir, id.binName));
    await symlink(`../../../${id.installSubdir}/libwindshare_shell.so`, join(nautilusExtDir, id.nautilusLibName));

    await cp(join(staging, 'icons'), join(shareDir, 'icons'), { recursive: true });
    await writeDesktopIntegrationFiles(shareDir, id, `/usr/lib/${id.installSubdir}/windshare`);

    const depends = await resolveDebDepends(shlibWork, elfBinaries, id);
    const control = [
      `Package: ${id.packageName}`,
      `Version: ${id.version}`,
      'Section: net',
      'Priority: optional',
      `Architecture: ${id.debArchitecture}`,
      'Maintainer: WindShare <dev@ourworld.top>',
      `Depends: ${depends}`,
      'Recommends: zenity | kdialog | libnotify-bin',
      'Description: WindShare desktop application with file manager sharing',
      ' End-to-end encrypted instant file and folder sharing with top-level',
      ' right-click integration for GNOME Nautilus 43+, KDE Dolphin, and Cinnamon Nemo.',
      '',
    ].join('\n');
    await writeFile(join(debianDir, 'control'), control);

    const postinst = debPostinstScript(id);
    const postrm = [
      '#!/bin/sh',
      'set -e',
      'if command -v update-desktop-database >/dev/null 2>&1; then',
      '  update-desktop-database -q /usr/share/applications || true',
      'fi',
      'if command -v gtk-update-icon-cache >/dev/null 2>&1; then',
      '  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true',
      'fi',
      '',
    ].join('\n');
    await writeFile(join(debianDir, 'postinst'), postinst);
    await writeFile(join(debianDir, 'postrm'), postrm);

    await normalizeDebPermissions(debRoot, new Set([
      ...elfBinaries,
      join(debianDir, 'postinst'),
      join(debianDir, 'postrm'),
    ]));

    const debPath = join(outputDir, `${id.packageName}_${id.version}_${id.debArchitecture}.deb`);
    const result = spawnSync('dpkg-deb', ['--build', '--root-owner-group', debRoot, debPath], {
      stdio: 'inherit',
    });
    if (result.error || result.status !== 0) {
      throw result.error ?? new Error(`dpkg-deb failed with status ${result.status}`);
    }
    return debPath;
  } finally {
    await Promise.all([
      rm(debRoot, { recursive: true, force: true }),
      rm(shlibWork, { recursive: true, force: true }),
    ]);
  }
}
