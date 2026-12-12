import { createHash } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { buildDesktop, buildWindowsPayload } from './build.mjs';
import { writeWindowsManifests } from './install/windows/metadata.mjs';
import { resolveWindowsSdk } from './install/windows/build/sdk.mjs';
import { windowsPayloadArchitecture } from './install/windows/build/target.mjs';
import { resolveWindowsPackagingPlan } from './install/windows/plan.mjs';
import { buildWindowsInstaller, findInnoCompiler } from './install/windows/build-installer.mjs';
import { linuxIdentity, writeLinuxMeta, writeLinuxTemplates } from './install/linux/entries.mjs';
import { buildDebPackage, hasDpkgDeb } from './install/linux/build-deb.mjs';
import { buildMacosAppBundle } from './install/macos/bundle.mjs';
import { macosIdentity, stageMacosInstaller } from './install/macos/entries.mjs';

const SAFE_MANIFEST_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/u;
const DEFAULT_CARGO_COMMAND = ['rustup', 'run', 'stable', 'cargo'];

const desktop = dirname(fileURLToPath(import.meta.url));
const root = dirname(desktop);

function parseBooleanEnv(name, raw, defaultValue) {
  if (raw === undefined || raw === null || raw.trim() === '') return defaultValue;
  const normalized = raw.trim().toLowerCase();
  if (['1', 'true', 'yes'].includes(normalized)) return true;
  if (['0', 'false', 'no'].includes(normalized)) return false;
  throw new Error(`${name} must be a boolean (0/1/true/false), got "${raw}"`);
}

function parseChecksumManifestName(raw) {
  const trimmed = raw?.trim() || null;
  if (!trimmed) return null;
  if (!SAFE_MANIFEST_NAME_PATTERN.test(trimmed)) {
    throw new Error(`Invalid WINDSHARE_DESKTOP_CHECKSUM_MANIFEST filename: "${trimmed}"`);
  }
  return trimmed;
}

export function resolveDesktopPackagingPlan({
  platform = process.platform,
  arch = process.arch,
  argv = process.argv.slice(2),
  env = process.env,
  rootDir = root,
  findInnoCompilerFn = findInnoCompiler,
  resolveWindowsSdkFn = resolveWindowsSdk,
  hasDpkgDebFn = hasDpkgDeb,
} = {}) {
  const profile = argv[0] ?? 'release';
  if (!['debug', 'release'].includes(profile)) {
    throw new Error('Expected debug or release profile');
  }
  const cargo = argv.length > 1 ? argv.slice(1) : [...DEFAULT_CARGO_COMMAND];
  const channel = env.WINDSHARE_INSTALL_CHANNEL ?? 'development';
  const outDir = env.WINDSHARE_DESKTOP_OUT?.trim()
    ? resolve(env.WINDSHARE_DESKTOP_OUT.trim())
    : join(rootDir, 'dist', 'desktop');
  const trimmedArchiveEnv = env.WINDSHARE_DESKTOP_ARCHIVE?.trim() ?? '';
  if (platform === 'win32' && trimmedArchiveEnv !== '') {
    throw new Error(
      'WINDSHARE_DESKTOP_ARCHIVE is not supported on Windows (Windows desktop packaging produces only the Inno Setup .exe installer)',
    );
  }
  // Windows ships only the Inno Setup .exe installer; tarballs apply to Linux and macOS
  // (default-on, opt-out on Linux when building .deb-only packages).
  const includeArchive = platform === 'win32'
    ? false
    : parseBooleanEnv('WINDSHARE_DESKTOP_ARCHIVE', trimmedArchiveEnv, true);
  const checksumManifestName = parseChecksumManifestName(env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST);

  const windowsPlan = platform === 'win32'
    ? resolveWindowsPackagingPlan({
      channel,
      profile,
      registrationMode: env.WINDSHARE_WINDOWS_REGISTRATION_MODE,
      releaseVersion: env.WINDSHARE_RELEASE_VERSION,
      packageVersion: env.WINDSHARE_PACKAGE_VERSION,
      signingThumbprint: env.WINDSHARE_SIGNING_THUMBPRINT,
      publisher: env.WINDSHARE_PACKAGE_PUBLISHER,
    })
    : null;
  const packageIdentity = {
    channel,
    version: env.WINDSHARE_PACKAGE_VERSION,
    architecture: arch === 'arm64' ? 'arm64' : 'x64',
  };
  const linuxConfig = platform === 'linux' ? linuxIdentity(packageIdentity) : null;
  const macosConfig = platform === 'darwin' ? macosIdentity(packageIdentity) : null;

  // Validate required packaging tools and non-empty outputs before compiling Rust/Go so missing
  // prerequisites fail immediately rather than after a full build.
  let windows = null;
  if (windowsPlan) {
    const isccPath = findInnoCompilerFn(env);
    if (!isccPath) {
      throw new Error(
        'Inno Setup compiler (ISCC.exe) is required for Windows desktop packaging (install Inno Setup 6 or set WINDSHARE_ISCC)',
      );
    }
    windows = { plan: windowsPlan, isccPath, sdk: resolveWindowsSdkFn(windowsPlan, env, arch) };
  }
  const includeDeb = platform === 'linux' && hasDpkgDebFn();
  if (!includeArchive && !windows && !includeDeb) {
    throw new Error(
      platform === 'linux'
        ? 'Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1 or install dpkg-deb'
        : 'Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1',
    );
  }

  return {
    platform,
    arch,
    profile,
    cargo,
    outDir,
    includeArchive,
    includeDeb,
    checksumManifestName,
    windows,
    linuxConfig,
    macosConfig,
  };
}

async function sha256File(filePath) {
  return createHash('sha256').update(await readFile(filePath)).digest('hex');
}

function buildPackageReadme(platform) {
  const lines = [
    'WindShare desktop: keep the executable and Go host library together.',
    'Run windshare to select real files and folders, or drop a selection into the window.',
    'Uses saved wind relay/frontend settings, with in-app manual setup when needed.',
    'Closing asks before stopping unfinished shares, then waits for shutdown.',
  ];
  if (platform === 'win32') {
    lines.push(
      'The Windows installer offers File Explorer integration on compatible systems.',
      'Remove via Windows Settings (Installed apps).',
    );
  } else if (platform === 'linux') {
    lines.push(
      'Linux: ./install.sh (current user, including XFCE Thunar and Nautilus Scripts fallback) or sudo ./install.sh --system / .deb package (top-level GNOME Nautilus 43+ extension, Dolphin, and Nemo; no Thunar).',
      'Remove with uninstall.sh or apt.',
    );
  } else if (platform === 'darwin') {
    lines.push(
      'macOS: ./install.sh (current user ~/Applications) or sudo ./install.sh --system (/Applications) for Dock drag-and-drop, Finder Services, and CLI launcher.',
      'Remove with ./uninstall.sh.',
    );
  }
  return lines.join('\n') + '\n';
}

async function packageDesktop(plan) {
  const {
    platform,
    arch,
    profile,
    cargo,
    outDir,
    includeArchive,
    includeDeb,
    checksumManifestName,
    windows,
    linuxConfig,
    macosConfig,
  } = plan;

  const buildEnv = { ...process.env };
  if (windows) {
    const { sdk, plan: windowsPlan } = windows;
    // Only installer builds participate in the installed app's taskbar group.
    buildEnv.WINDSHARE_WINDOWS_APP_USER_MODEL_ID = windowsPlan.identity.name;
    buildEnv.WINDSHARE_WINDOWS_DISPLAY_NAME = windowsPlan.identity.displayName;
    buildEnv.WINDSHARE_WINDOWS_SDK_BIN = sdk.directory;
    // Generated development versions change every two seconds. Only explicit
    // stamps should invalidate Cargo's PE resource and link caches.
    if (windowsPlan.explicitVersion) buildEnv.WINDSHARE_PACKAGE_VERSION = windowsPlan.version;
    console.log(JSON.stringify({
      event: 'windows_sdk_selected', channel: windowsPlan.channel, version: windowsPlan.version,
      payloadKind: windowsPlan.payloadKind, sdkVersion: sdk.version, sdkArch: sdk.arch, directory: sdk.directory,
    }));
  }

  const buildOptions = [
    '--manifest-path', join(desktop, 'Cargo.toml'), '--locked',
    '--jobs', process.env.CARGO_BUILD_JOBS ?? '2', ...(profile === 'release' ? ['--release'] : []),
  ];
  const artifacts = windows
    ? buildWindowsPayload(cargo, buildOptions, buildEnv)
    : await buildDesktop([...cargo, 'build', '--workspace', ...buildOptions], buildEnv);
  const windowsTarget = windows
    ? windows.plan.forTarget(await windowsPayloadArchitecture(artifacts))
    : null;
  const executable = windows ? 'windshare.exe' : basename(artifacts.executable);
  await mkdir(outDir, { recursive: true });
  // Always stage in the OS temp directory so clean-room checkouts and custom output dirs
  // never create leftover directories inside the repository tree.
  const staging = await mkdtemp(join(tmpdir(), 'windshare-desktop-stage-'));
  let archive = null;
  let hash = null;
  let installer = null;
  let installerSha256 = null;
  let deb = null;
  let debSha256 = null;
  const manifestEntries = [];

  async function recordArtifactChecksum(filePath, filename = basename(filePath)) {
    const digest = await sha256File(filePath);
    if (checksumManifestName) {
      manifestEntries.push({ hash: digest, filename });
    } else {
      await writeFile(filePath + '.sha256', digest + '\n');
    }
    return digest;
  }

  try {
    let hostCheckExecutable = join(staging, executable);
    if (macosConfig) {
      const bundle = await buildMacosAppBundle({
        staging,
        desktopDir: desktop,
        cargo,
        executable: artifacts.executable,
        hostLibrary: artifacts.library,
        id: macosConfig,
      });
      await stageMacosInstaller(staging, macosConfig);
      hostCheckExecutable = bundle.executablePath;
    } else {
      await copyFile(artifacts.executable, hostCheckExecutable);
      for (const source of [artifacts.library, ...(artifacts.shell ? [artifacts.shell] : [])]) {
        await copyFile(source, join(staging, basename(source)));
      }
    }
    await copyFile(join(root, 'LICENSE'), join(staging, 'LICENSE'));
    await copyFile(join(root, 'NOTICE'), join(staging, 'NOTICE'));
    const thirdPartyLicenses = join(staging, 'THIRD_PARTY_LICENSES');
    await mkdir(thirdPartyLicenses, { recursive: true });
    await copyFile(join(root, 'third_party', 'pion', 'sctp', 'LICENSE'), join(thirdPartyLicenses, 'pion-sctp-LICENSE'));
    await copyFile(
      join(desktop, 'crates', 'windshare-ui', 'assets', 'fonts', 'OFL.txt'),
      join(thirdPartyLicenses, 'manrope-OFL.txt'),
    );
    await writeFile(join(staging, 'README.txt'), buildPackageReadme(platform));

    if (windows) {
      await copyFile(artifacts.runtime, join(staging, 'windshare_desktop.dll'));
      await copyFile(artifacts.probe, join(staging, 'windshare-probe.exe'));
      console.log(JSON.stringify({
        event: 'windows_payload_staged', channel: windows.plan.channel, version: windows.plan.version,
        bootstrap: artifacts.executable, executable: join(staging, executable),
        runtime: artifacts.runtime, host: artifacts.library,
      }));
      const identityDirectory = join(staging, 'identity');
      await writeWindowsManifests(identityDirectory, windowsTarget.config);
      const isSparseMsix = windows.plan.payloadKind !== 'classic';
      const assetArgs = [
        ...cargo.slice(1), 'run', '--manifest-path', join(desktop, 'Cargo.toml'),
        '--locked', '-p', 'windshare-shell', '--example', 'package_assets', '--',
        ...(isSparseMsix
          ? ['--windows-sparse', staging, join(staging, 'Assets')]
          : ['--windows-classic', staging]),
      ];
      const assets = spawnSync(cargo[0], assetArgs, { stdio: 'inherit' });
      if (assets.error || assets.status !== 0) throw assets.error ?? new Error('Icon rendering failed');
      if (isSparseMsix) {
        await copyFile(
          join(desktop, 'install', 'windows', 'register-identity.ps1'),
          join(staging, 'register-identity.ps1'),
        );
      }
      const payloadPrepArgs = [
        '-NoProfile', '-ExecutionPolicy', 'Bypass',
        '-File', join(desktop, 'install', 'windows', 'prepare-payload.ps1'),
        '-Directory', staging, '-SdkBin', windows.sdk.directory,
      ];
      if (windows.plan.signingThumbprint) {
        payloadPrepArgs.push('-SigningThumbprint', windows.plan.signingThumbprint);
      }
      const payloadPrep = spawnSync('powershell.exe', payloadPrepArgs, { stdio: 'inherit' });
      if (payloadPrep.error || payloadPrep.status !== 0) {
        throw payloadPrep.error ?? new Error('Windows payload preparation failed');
      }
    }

    if (platform === 'linux') {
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

    const check = spawnSync(hostCheckExecutable, ['--host-check'], { cwd: staging, timeout: 60_000 });
    if (check.error || check.status !== 0) throw check.error ?? new Error('Packaged host check failed');

    if (includeArchive) {
      archive = join(outDir, `windshare-${platform}-${arch}-${profile}.tar.gz`);
      const tar = spawnSync('tar', ['-czf', archive, '-C', staging, '.'], { stdio: 'inherit' });
      if (tar.error || tar.status !== 0) throw tar.error ?? new Error('Desktop archive failed');
      hash = await recordArtifactChecksum(archive);
    }

    if (windows) {
      const built = await buildWindowsInstaller({ ...windows, ...windowsTarget, staging, outputDir: outDir });
      installer = built.installerPath;
      installerSha256 = await recordArtifactChecksum(installer, built.filename);
    }

    if (includeDeb) {
      deb = await buildDebPackage({ staging, outputDir: outDir, id: linuxConfig });
      debSha256 = await recordArtifactChecksum(deb);
    }

    if (!archive && !installer && !deb) {
      throw new Error('Desktop packaging produced no output artifacts');
    }

    if (checksumManifestName) {
      manifestEntries.sort((left, right) => left.filename.localeCompare(right.filename, 'en'));
      const content = manifestEntries.map(entry => `${entry.hash}  ${entry.filename}\n`).join('');
      await writeFile(join(outDir, checksumManifestName), content, 'utf8');
    }
  } finally {
    await rm(staging, { recursive: true, force: true });
  }

  console.log(JSON.stringify({
    ...(archive ? { archive, sha256: hash } : {}),
    ...(installer ? {
      installer,
      installerSha256,
      architecture: windowsTarget.config.architecture,
      payloadKind: windows.plan.payloadKind,
      signed: Boolean(windows.plan.signingThumbprint),
    } : {}),
    ...(deb ? { deb, debSha256 } : {}),
    ...(checksumManifestName ? { checksumManifest: join(outDir, checksumManifestName) } : {}),
  }));
}

function isEntrypoint(metaUrl) {
  if (!process.argv[1]) return false;
  const entry = resolve(process.argv[1]);
  const self = fileURLToPath(metaUrl);
  return process.platform === 'win32' ? entry.toLowerCase() === self.toLowerCase() : entry === self;
}

if (isEntrypoint(import.meta.url)) {
  await packageDesktop(resolveDesktopPackagingPlan());
}
