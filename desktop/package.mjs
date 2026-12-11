import { chmod, copyFile, mkdir, mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { basename, dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { buildDesktop } from './build.mjs';
import { identity, writeIdentity } from './install/identity.mjs';
import { linuxIdentity, writeLinuxMeta, writeLinuxTemplates } from './install/linux/entries.mjs';
import { buildDebPackage, hasDpkgDeb } from './install/linux/build-deb.mjs';
import { buildMacosAppBundle } from './install/macos/bundle.mjs';
import { macosIdentity, writeMacosMeta } from './install/macos/entries.mjs';

const desktop = dirname(fileURLToPath(import.meta.url));
const root = dirname(desktop);
const profile = process.argv[2] ?? 'release';
if (!['debug', 'release'].includes(profile)) throw new Error('Expected debug or release profile');
const cargo = process.argv.length > 3 ? process.argv.slice(3) : ['rustup', 'run', 'stable', 'cargo'];
const channel = process.env.WINDSHARE_INSTALL_CHANNEL ?? 'development';
const architecture = process.arch === 'arm64' ? 'arm64' : 'x64';
const windowsConfig = process.platform === 'win32'
  ? identity({
    channel,
    publisher: process.env.WINDSHARE_PACKAGE_PUBLISHER,
    version: process.env.WINDSHARE_PACKAGE_VERSION,
    architecture,
  })
  : null;
const linuxConfig = process.platform === 'linux'
  ? linuxIdentity({
    channel,
    version: process.env.WINDSHARE_PACKAGE_VERSION,
    architecture,
  })
  : null;
const macosConfig = process.platform === 'darwin'
  ? macosIdentity({
    channel,
    version: process.env.WINDSHARE_PACKAGE_VERSION,
    architecture,
  })
  : null;
const artifacts = await buildDesktop([
  ...cargo, 'build', '--workspace', '--manifest-path', join(desktop, 'Cargo.toml'), '--locked',
  '--jobs', process.env.CARGO_BUILD_JOBS ?? '2', ...(profile === 'release' ? ['--release'] : []),
]);
const executable = basename(artifacts.executable);
const output = join(root, 'dist', 'desktop');
await mkdir(output, { recursive: true });
const staging = await mkdtemp(join(output, 'windshare-'));
if (process.platform !== 'darwin') {
  for (const source of [artifacts.executable, artifacts.library, ...(artifacts.shell ? [artifacts.shell] : [])]) {
    await copyFile(source, join(staging, basename(source)));
  }
}
await copyFile(join(root, 'LICENSE'), join(staging, 'LICENSE'));
await writeFile(join(staging, 'README.txt'),
  'WindShare desktop: keep the executable and Go host library together.\n' +
  'Run windshare to select real files and folders, or drop a selection into the window.\n' +
  'Uses saved wind relay/frontend settings, with in-app manual setup when needed.\n' +
  'Closing asks before stopping unfinished shares, then waits for shutdown.\n' +
  'Windows 11: powershell.exe -File install.ps1 (requires a Windows-trusted signing certificate).\n' +
  'Development package: powershell.exe -File install.ps1 -DevelopmentRegistration (Developer Mode required).\n' +
  'Linux: ./install.sh (current user, including XFCE Thunar and Nautilus Scripts fallback) or sudo ./install.sh --system / .deb package (top-level GNOME Nautilus 43+ extension, Dolphin, and Nemo; no Thunar).\n' +
  'macOS: ./install.sh (current user ~/Applications) or sudo ./install.sh --system (/Applications) for Finder Share menu, Services, and Dock drag-and-drop.\n' +
  'Remove with uninstall.ps1 (Windows) or uninstall.sh (Linux / macOS).\n');
if (process.platform === 'win32') {
  if (!artifacts.shell) throw new Error('Cargo did not report the Explorer DLL');
  const identityDirectory = join(staging, 'identity');
  await writeIdentity(identityDirectory, windowsConfig);
  const assetDirectory = join(staging, 'Assets');
  const assets = spawnSync(cargo[0], [...cargo.slice(1), 'run', '--manifest-path', join(desktop, 'Cargo.toml'),
    '--locked', '-p', 'windshare-shell', '--example', 'package_assets', '--', assetDirectory], { stdio: 'inherit' });
  if (assets.error || assets.status !== 0) throw assets.error ?? new Error('Icon rendering failed');
  await copyFile(join(assetDirectory, 'windshare.ico'), join(staging, 'windshare.ico'));
  for (const script of ['install.ps1', 'uninstall.ps1', 'lifetime.ps1']) {
    await copyFile(join(desktop, 'install', script), join(staging, script));
  }
  const identityBuild = spawnSync('powershell.exe', ['-NoProfile', '-ExecutionPolicy', 'Bypass',
    '-File', join(desktop, 'install', 'build-identity.ps1'), '-Directory', staging], { stdio: 'inherit' });
  if (identityBuild.error || identityBuild.status !== 0) throw identityBuild.error ?? new Error('Identity package build failed');
}
if (process.platform === 'linux') {
  if (!artifacts.shell) throw new Error('Cargo did not report the Linux Nautilus shell extension');
  const iconDirectory = join(staging, 'icons');
  const assets = spawnSync(cargo[0], [...cargo.slice(1), 'run', '--manifest-path', join(desktop, 'Cargo.toml'),
    '--locked', '-p', 'windshare-shell', '--example', 'package_assets', '--',
    '--linux', linuxConfig.appId, iconDirectory], { stdio: 'inherit' });
  if (assets.error || assets.status !== 0) throw assets.error ?? new Error('Linux icon rendering failed');
  await writeLinuxMeta(staging, linuxConfig);
  await writeLinuxTemplates(staging, linuxConfig);
  for (const script of ['install.sh', 'uninstall.sh', 'thunar-uca.py']) {
    const destination = join(staging, script);
    await copyFile(join(desktop, 'install', 'linux', script), destination);
    await chmod(destination, 0o755);
  }
}
let hostCheckExecutable = join(staging, executable);
if (process.platform === 'darwin') {
  const bundle = await buildMacosAppBundle({
    staging,
    desktopDir: desktop,
    cargo,
    profile,
    executable: artifacts.executable,
    hostLibrary: artifacts.library,
    id: macosConfig,
  });
  await writeMacosMeta(staging, macosConfig);
  for (const script of ['install.sh', 'uninstall.sh']) {
    const destination = join(staging, script);
    await copyFile(join(desktop, 'install', 'macos', script), destination);
    await chmod(destination, 0o755);
  }
  hostCheckExecutable = bundle.executablePath;
}
const check = spawnSync(hostCheckExecutable, ['--host-check'], { cwd: staging, timeout: 60_000 });
if (check.error || check.status !== 0) throw check.error ?? new Error('Packaged host check failed');
const archive = join(output, `windshare-${process.platform}-${process.arch}-${profile}.tar.gz`);
const tar = spawnSync('tar', ['-czf', archive, '-C', staging, '.'], { stdio: 'inherit' });
if (tar.error || tar.status !== 0) throw tar.error ?? new Error('Desktop archive failed');
const { createHash } = await import('node:crypto');
const hash = createHash('sha256').update(await readFile(archive)).digest('hex');
await writeFile(archive + '.sha256', hash + '\n');
let deb = null;
let debSha256 = null;
if (process.platform === 'linux' && hasDpkgDeb()) {
  deb = await buildDebPackage({ staging, outputDir: output, id: linuxConfig });
  debSha256 = createHash('sha256').update(await readFile(deb)).digest('hex');
  await writeFile(deb + '.sha256', debSha256 + '\n');
}
console.log(JSON.stringify({ directory: staging, archive, sha256: hash, ...(deb ? { deb, debSha256 } : {}) }));
