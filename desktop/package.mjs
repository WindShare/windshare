import { createHash } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { basename, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { buildDesktop } from './build.mjs';
import { writeIdentity } from './install/identity.mjs';
import { buildWindowsInstaller, findInnoCompiler } from './install/windows/build-installer.mjs';
import { resolveWindowsPackagingPlan } from './install/windows/inno.mjs';
import { linuxIdentity, writeLinuxMeta, writeLinuxTemplates } from './install/linux/entries.mjs';
import { buildDebPackage, hasDpkgDeb } from './install/linux/build-deb.mjs';

const WIND_BUILD_INFO_PACKAGE = 'github.com/windshare/windshare/internal/buildinfo';

const desktop = dirname(fileURLToPath(import.meta.url));
const root = dirname(desktop);
const profile = process.argv[2] ?? 'release';
if (!['debug', 'release'].includes(profile)) throw new Error('Expected debug or release profile');
const cargo = process.argv.length > 3 ? process.argv.slice(3) : ['rustup', 'run', 'stable', 'cargo'];
const channel = process.env.WINDSHARE_INSTALL_CHANNEL ?? 'development';
const architecture = process.arch === 'arm64' ? 'arm64' : 'x64';
const requireInstaller = process.env.WINDSHARE_REQUIRE_INSTALLER === '1' || channel === 'release';
const explicitOutDir = process.env.WINDSHARE_DESKTOP_OUT?.trim() || null;

const windowsPlan = process.platform === 'win32'
  ? resolveWindowsPackagingPlan({
    channel,
    releaseVersion: process.env.WINDSHARE_RELEASE_VERSION,
    releaseCommit: process.env.WINDSHARE_RELEASE_COMMIT,
    packageVersion: process.env.WINDSHARE_PACKAGE_VERSION,
    architecture,
    signingThumbprint: process.env.WINDSHARE_SIGNING_THUMBPRINT,
    publisher: process.env.WINDSHARE_PACKAGE_PUBLISHER,
  })
  : null;
const windowsConfig = windowsPlan?.config ?? null;
const linuxConfig = process.platform === 'linux'
  ? linuxIdentity({
    channel,
    version: process.env.WINDSHARE_PACKAGE_VERSION,
    architecture,
  })
  : null;

if (windowsConfig) {
  // Export the resolved version so windshare-desktop's build.rs embeds the exact
  // same PE FileVersion/ProductVersion as the installer and identity manifest.
  process.env.WINDSHARE_PACKAGE_VERSION = windowsConfig.version;
}

const artifacts = await buildDesktop([
  ...cargo, 'build', '--workspace', '--manifest-path', join(desktop, 'Cargo.toml'), '--locked',
  '--jobs', process.env.CARGO_BUILD_JOBS ?? '2', ...(profile === 'release' ? ['--release'] : []),
]);
const executable = basename(artifacts.executable);
const defaultOutput = join(root, 'dist', 'desktop');
const output = explicitOutDir ? resolve(explicitOutDir) : defaultOutput;
await mkdir(output, { recursive: true });
await mkdir(defaultOutput, { recursive: true });
const staging = await mkdtemp(join(defaultOutput, 'windshare-'));
let archive = null;
let hash = null;
let installer = null;
let installerSha256 = null;
let deb = null;
let debSha256 = null;
try {

async function sha256File(filePath) {
  return createHash('sha256').update(await readFile(filePath)).digest('hex');
}

function buildBundledWindCli(stagingDir, plan) {
  const destination = join(stagingDir, 'wind.exe');
  const args = ['build', '-trimpath', '-buildvcs=false'];
  if (plan.releaseVersion && plan.releaseCommit) {
    const ldflags = [
      `-X ${WIND_BUILD_INFO_PACKAGE}.release=${plan.releaseVersion}`,
      `-X ${WIND_BUILD_INFO_PACKAGE}.commit=${plan.releaseCommit}`,
      `-X ${WIND_BUILD_INFO_PACKAGE}.dirty=false`,
    ].join(' ');
    args.push('-ldflags', ldflags);
  }
  args.push('-o', destination, './cmd/wind');
  const env = {
    ...process.env,
    GOWORK: 'off',
    GOTOOLCHAIN: 'local',
    CGO_ENABLED: '0',
    GOOS: 'windows',
    GOARCH: plan.config.goArch,
  };
  const build = spawnSync('go', args, { cwd: root, env, stdio: 'inherit' });
  if (build.error || build.status !== 0) {
    throw build.error ?? new Error(`Bundled wind CLI build failed (exit ${build.status})`);
  }
  const versionProbe = spawnSync(destination, ['--version'], { cwd: stagingDir, encoding: 'utf8', timeout: 15_000 });
  if (versionProbe.error || versionProbe.status !== 0) {
    throw versionProbe.error ?? new Error(`Bundled wind --version failed: ${versionProbe.stderr}`);
  }
  if (plan.releaseVersion && plan.releaseCommit) {
    if (versionProbe.stderr.length !== 0) {
      throw new Error(`Bundled wind --version wrote unexpected stderr: ${versionProbe.stderr}`);
    }
    const expected = `wind ${plan.releaseVersion} (${plan.releaseCommit})`;
    if (versionProbe.stdout.trim() !== expected) {
      throw new Error(`Bundled wind version = "${versionProbe.stdout.trim()}", want "${expected}"`);
    }
  }
  return destination;
}

for (const source of [artifacts.executable, artifacts.library, ...(artifacts.shell ? [artifacts.shell] : [])]) {
  await copyFile(source, join(staging, basename(source)));
}
await copyFile(join(root, 'LICENSE'), join(staging, 'LICENSE'));
await writeFile(join(staging, 'README.txt'),
  'WindShare desktop: keep the executable and Go host library together.\n' +
  'Run windshare to select real files and folders, or drop a selection into the window.\n' +
  'Uses saved wind relay/frontend settings, with in-app manual setup when needed.\n' +
  'Closing asks before stopping unfinished shares, then waits for shutdown.\n' +
  'Windows: run the WindShare Windows installer (.exe) to install WindShare, wind CLI, and Explorer integration.\n' +
  'Windows development Sparse Package: powershell.exe -File install.ps1 -DevelopmentRegistration (Developer Mode required).\n' +
  'Linux: ./install.sh (current user, including XFCE Thunar and Nautilus Scripts fallback) or sudo ./install.sh --system / .deb package (top-level GNOME Nautilus 43+ extension, Dolphin, and Nemo; no Thunar).\n' +
  'Remove via Windows Settings (Installed apps) / uninstall.ps1 (Windows) or uninstall.sh (Linux).\n');

if (process.platform === 'win32') {
  if (!artifacts.shell) throw new Error('Cargo did not report the Explorer DLL');
  buildBundledWindCli(staging, windowsPlan);
  const identityDirectory = join(staging, 'identity');
  await writeIdentity(identityDirectory, windowsConfig);
  const assetDirectory = join(staging, 'Assets');
  const assets = spawnSync(cargo[0], [...cargo.slice(1), 'run', '--manifest-path', join(desktop, 'Cargo.toml'),
    '--locked', '-p', 'windshare-shell', '--example', 'package_assets', '--', assetDirectory], { stdio: 'inherit' });
  if (assets.error || assets.status !== 0) throw assets.error ?? new Error('Icon rendering failed');
  await copyFile(join(assetDirectory, 'windshare.ico'), join(staging, 'windshare.ico'));
  await copyFile(join(assetDirectory, 'windshare-app.ico'), join(staging, 'windshare-app.ico'));
  if (windowsConfig.registrationMode === 'sparse-msix') {
    for (const script of ['install.ps1', 'uninstall.ps1', 'lifetime.ps1']) {
      await copyFile(join(desktop, 'install', script), join(staging, script));
    }
    await copyFile(
      join(desktop, 'install', 'windows', 'register-identity.ps1'),
      join(staging, 'register-identity.ps1'),
    );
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

const check = spawnSync(join(staging, executable), ['--host-check'], { cwd: staging, timeout: 60_000 });
if (check.error || check.status !== 0) throw check.error ?? new Error('Packaged host check failed');

if (!explicitOutDir) {
  archive = join(output, `windshare-${process.platform}-${process.arch}-${profile}.tar.gz`);
  const tar = spawnSync('tar', ['-czf', archive, '-C', staging, '.'], { stdio: 'inherit' });
  if (tar.error || tar.status !== 0) throw tar.error ?? new Error('Desktop archive failed');
  hash = await sha256File(archive);
  await writeFile(archive + '.sha256', hash + '\n');
}

if (process.platform === 'win32') {
  const iscc = findInnoCompiler();
  if (!iscc && requireInstaller) {
    throw new Error('Inno Setup compiler (ISCC.exe) is required for Windows release packaging');
  }
  if (iscc) {
    const built = await buildWindowsInstaller({
      staging,
      outputDir: output,
      config: windowsConfig,
      releaseVersion: windowsPlan.releaseVersion,
      displayVersion: windowsPlan.displayVersion,
      profile,
      signingThumbprint: windowsPlan.signingThumbprint,
      includeCli: true,
      isccPath: iscc,
    });
    installer = built.installerPath;
    installerSha256 = await sha256File(installer);
    if (explicitOutDir) {
      const checksumName = `SHA256SUMS-desktop-windows-${windowsConfig.goArch}`;
      await writeFile(join(output, checksumName), `${installerSha256}  ${built.filename}\n`, 'utf8');
    } else {
      await writeFile(installer + '.sha256', installerSha256 + '\n');
    }
  }
}

if (process.platform === 'linux' && hasDpkgDeb()) {
  deb = await buildDebPackage({ staging, outputDir: output, id: linuxConfig });
  debSha256 = await sha256File(deb);
  await writeFile(deb + '.sha256', debSha256 + '\n');
}
} finally {
  if (explicitOutDir) {
    await rm(staging, { recursive: true, force: true });
  }
}

console.log(JSON.stringify({
  directory: explicitOutDir ? null : staging,
  ...(archive ? { archive, sha256: hash } : {}),
  ...(installer ? { installer, installerSha256, registrationMode: windowsConfig.registrationMode } : {}),
  ...(deb ? { deb, debSha256 } : {}),
}));
