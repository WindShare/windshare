import { chmod, copyFile, cp, lstat, mkdir, mkdtemp, readdir, readFile, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { LICENSE_FILES } from '../licenses.mjs';
import { normalizeDirectoryPermissions, warnShadowingUserInstallSh, writeDesktopIntegrationFiles } from './entries.mjs';

// Allow `~` so valid Debian pre-release versions (e.g. `1.2.3~rc1`) remain packageable.
const SAFE_DEB_FILENAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._+~-]{0,175}\.deb$/u;
const HOMEPAGE_URL = 'https://github.com/WindShare/windshare';

// Runtime fallback matching `gpui-pre-linux` (X11/xkbcommon + Vulkan; text rendering
// uses pure-Rust `cosmic-text` and Wayland stays optionally dlopen'd) when
// `dpkg-shlibdeps` is unavailable on the packaging host.
export const FALLBACK_DEB_DEPENDS = [
  'libc6',
  'libgcc-s1',
  'libvulkan1',
  'libxkbcommon0',
  'libxkbcommon-x11-0',
  'libxcb1',
].join(', ');

export function hasDpkgDeb() {
  const result = spawnSync('dpkg-deb', ['--version'], { stdio: 'ignore' });
  return !result.error && result.status === 0;
}

export function hasDpkgShlibDeps() {
  const result = spawnSync('dpkg-shlibdeps', ['--version'], { stdio: 'ignore' });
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

function shlibDepsFailureDetail(result) {
  return [
    result.error?.message,
    result.status != null && `exit ${result.status}`,
    result.stderr?.trim(),
  ].filter(Boolean).join(': ') || 'no shlibs:Depends emitted';
}

async function resolveDebDepends(workDir, binaries, id, { requireShlibDeps = false, run = spawnSync } = {}) {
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
  const result = run('dpkg-shlibdeps', args, { cwd: workDir, encoding: 'utf8' });
  if (!result.error && result.status === 0) {
    const parsed = parseShlibDeps(result.stdout ?? '');
    if (parsed) {
      // `libvulkan1` is dlopen'd by wgpu/ash rather than DT_NEEDED, so ensure it stays listed.
      // `libwayland-client0` stays intentionally optional via dlopen (so pure-X11 installs
      // do not pull Wayland), and `gpui-pre-linux` renders text via pure-Rust `cosmic-text`
      // without loading `libfontconfig1` or `libfreetype6` at runtime.
      const depends = /\blibvulkan1\b/u.test(parsed) ? parsed : `${parsed}, libvulkan1`;
      console.log(JSON.stringify({
        event: 'linux_deb_depends_resolved',
        source: 'dpkg-shlibdeps',
        packageName: id.packageName,
        architecture: id.debArchitecture,
        depends,
      }));
      return depends;
    }
  }
  const detail = shlibDepsFailureDetail(result);
  if (requireShlibDeps) {
    throw new Error(`dpkg-shlibdeps is required for release .deb packaging (${detail})`);
  }
  console.log(JSON.stringify({
    event: 'linux_deb_depends_resolved',
    source: 'fallback',
    packageName: id.packageName,
    architecture: id.debArchitecture,
    reason: detail,
    depends: FALLBACK_DEB_DEPENDS,
  }));
  return FALLBACK_DEB_DEPENDS;
}

async function computeInstalledSizeKiB(root) {
  let bytes = 0;
  const walk = async directory => {
    const entries = await readdir(directory);
    for (const entry of entries) {
      if (directory === root && entry === 'DEBIAN') continue;
      const fullPath = join(directory, entry);
      const stats = await lstat(fullPath);
      if (stats.isSymbolicLink()) continue;
      if (stats.isDirectory()) {
        await walk(fullPath);
      } else {
        bytes += stats.size;
      }
    }
  };
  await walk(root);
  return Math.max(1, Math.ceil(bytes / 1024));
}

// dpkg cannot see files placed by the standalone installer. Check before
// unpacking, while the archive uninstaller still has its original payload.
export function debPreinstScript(id) {
  return [
    '#!/bin/sh',
    'set -e',
    `app_dir="\${DPKG_ROOT:-}/usr/lib/${id.installSubdir}"`,
    'if [ "$1" = install ]; then',
    '  for path in "$app_dir/.archive-receipt" "$app_dir/windshare"; do',
    '    if [ -e "$path" ] || [ -L "$path" ]; then',
    '      echo "An existing WindShare installation was found in $app_dir. Remove it before installing this package." >&2',
    '      exit 1',
    '    fi',
    '  done',
    'fi',
    '',
  ].join('\n');
}

export function debPostinstScript(id) {
  return [
    '#!/bin/sh',
    'set -e',
    'if command -v update-desktop-database >/dev/null 2>&1; then',
    '  update-desktop-database -q /usr/share/applications || true',
    'fi',
    'if command -v gtk-update-icon-cache >/dev/null 2>&1; then',
    '  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true',
    'fi',
    warnShadowingUserInstallSh(id),
    'if [ "$1" = "configure" ]; then',
    '  echo "WindShare installed. If GNOME Files (Nautilus 43+) is running, run \'nautilus -q\' to load the new context menu."',
    '  warn_shadowing_user_install || true',
    'fi',
    '',
  ].join('\n');
}

// Debian tools look for one uncompressed file. Keep the original notices
// intact and identify the component even when its license text is generic.
async function writeDebCopyright(staging, shareDir, packageName) {
  const directory = join(shareDir, 'doc', packageName);
  const sections = [];
  for (const name of LICENSE_FILES) {
    const text = await readFile(join(staging, name), 'utf8');
    sections.push(`${name}\n\n${text}`);
  }
  await mkdir(directory, { recursive: true });
  await writeFile(join(directory, 'copyright'), sections.join('\n\n'));
}

export async function buildDebPackage({
  staging,
  outputDir,
  plan,
  runShlibDeps = spawnSync,
}) {
  const { identity: id, plannedDebFilename: filename, requireShlibDeps, debCompressionLevel } = plan;
  if (typeof filename !== 'string' || !SAFE_DEB_FILENAME_PATTERN.test(filename)) {
    throw new Error(`Invalid Debian package filename: "${filename}"`);
  }
  const debRoot = await mkdtemp(join(tmpdir(), 'windshare-deb-'));
  const shlibWork = await mkdtemp(join(tmpdir(), 'windshare-shlibs-'));
  try {
    const appDir = join(debRoot, 'usr', 'lib', id.installSubdir);
    const binDir = join(debRoot, 'usr', 'bin');
    const nautilusExtDir = join(debRoot, 'usr', 'lib', id.multiarch, 'nautilus', 'extensions-4');
    const shareDir = join(debRoot, 'usr', 'share');
    const debianDir = join(debRoot, 'DEBIAN');
    await Promise.all([
      mkdir(appDir, { recursive: true }),
      mkdir(binDir, { recursive: true }),
      mkdir(nautilusExtDir, { recursive: true }),
      mkdir(shareDir, { recursive: true }),
      mkdir(debianDir, { recursive: true }),
    ]);

    await writeDebCopyright(staging, shareDir, id.packageName);
    for (const file of ['windshare', 'libwindshare_host.so', 'libwindshare_shell.so', 'README.txt']) {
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

    const depends = await resolveDebDepends(shlibWork, elfBinaries, id, {
      requireShlibDeps,
      run: runShlibDeps,
    });
    const installedSize = await computeInstalledSizeKiB(debRoot);
    const control = [
      `Package: ${id.packageName}`,
      `Version: ${id.version}`,
      'Section: net',
      'Priority: optional',
      `Architecture: ${id.debArchitecture}`,
      `Installed-Size: ${installedSize}`,
      'Maintainer: WindShare <dev@ourworld.top>',
      `Homepage: ${HOMEPAGE_URL}`,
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
    await writeFile(join(debianDir, 'preinst'), debPreinstScript(id));
    await writeFile(join(debianDir, 'postinst'), postinst);
    await writeFile(join(debianDir, 'postrm'), postrm);

    await normalizeDirectoryPermissions(debRoot, new Set([
      ...elfBinaries,
      join(debianDir, 'preinst'),
      join(debianDir, 'postinst'),
      join(debianDir, 'postrm'),
    ]));

    const debPath = join(outputDir, filename);
    const compression = debCompressionLevel === null ? [] : [`-z${debCompressionLevel}`];
    const started = performance.now();
    const result = spawnSync('dpkg-deb', [...compression, '--build', '--root-owner-group', debRoot, debPath], {
      stdio: 'inherit',
    });
    console.log(JSON.stringify({
      event: 'linux_deb_build_finished', filename, compressionLevel: debCompressionLevel ?? 'default',
      duration_ms: Math.round(performance.now() - started), status: result.status, signal: result.signal,
    }));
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
