import { createHash } from 'node:crypto';
import { copyFile, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import { buildDesktop, buildWindowsPayload } from './build.mjs';
import { stageLicenses } from './install/licenses.mjs';
import { DESKTOP_PROFILES } from './install/plan-validation.mjs';
import { writeWindowsManifests } from './install/windows/metadata.mjs';
import { prepareWindowsPayload } from './install/windows/build/payload.mjs';
import { resolveWindowsSdk } from './install/windows/build/sdk.mjs';
import { windowsPayloadArchitecture } from './install/windows/build/target.mjs';
import { resolveWindowsPackagingPlan } from './install/windows/plan.mjs';
import { buildWindowsInstaller, findInnoCompiler } from './install/windows/build-installer.mjs';
import { normalizeDirectoryPermissions, stageLinuxInstaller } from './install/linux/entries.mjs';
import { buildDebPackage, hasDpkgDeb, hasDpkgShlibDeps } from './install/linux/build-deb.mjs';
import { resolveLinuxPackagingPlan } from './install/linux/plan.mjs';
import { AD_HOC_SIGNING_IDENTITY, buildMacosAppBundle } from './install/macos/bundle.mjs';
import { macosIdentity, stageMacosInstaller } from './install/macos/entries.mjs';

const SAFE_MANIFEST_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/u;
const DEFAULT_CARGO_COMMAND = ['rustup', 'run', 'stable', 'cargo'];
const HOST_CHECK_TIMEOUT_MS = 60_000;
const HOST_CHECK_STDERR_TAIL_CHARS = 4096;
export const LINUX_ARCHIVE_ROOT_DIR = 'windshare-desktop';

const desktop = import.meta.dirname;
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

function macosArchiveFilename(profile, identity) {
  const target = `darwin-${identity.architecture}`;
  // Generated development versions change every two seconds. Local rebuilds replace one archive.
  if (identity.channel === 'development') {
    return `windshare-desktop-dev-${target}-${profile}.tar.gz`;
  }
  const suffix = profile === 'debug' ? '-debug' : '';
  return `windshare-desktop-v${identity.bundleVersion}-${target}${suffix}.tar.gz`;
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
  hasDpkgShlibDepsFn = hasDpkgShlibDeps,
} = {}) {
  if (!['win32', 'linux', 'darwin'].includes(platform)) {
    throw new Error(`Unsupported desktop platform: ${platform}`);
  }
  const profile = argv[0] ?? 'release';
  if (!DESKTOP_PROFILES.includes(profile)) {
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
      timestampUrl: env.WINDSHARE_SIGNING_TIMESTAMP_URL,
      publisher: env.WINDSHARE_PACKAGE_PUBLISHER,
    })
    : null;
  const linuxPlan = platform === 'linux'
    ? resolveLinuxPackagingPlan({
      channel,
      profile,
      releaseVersion: env.WINDSHARE_RELEASE_VERSION,
      packageVersion: env.WINDSHARE_PACKAGE_VERSION,
      architecture: arch,
    })
    : null;
  const macosConfig = platform === 'darwin'
    ? {
      appIdentity: macosIdentity({
        channel,
        version: env.WINDSHARE_PACKAGE_VERSION,
        architecture: arch,
      }),
      signingIdentity: env.WINDSHARE_MACOS_SIGN_IDENTITY?.trim() || AD_HOC_SIGNING_IDENTITY,
    }
    : null;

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
  let linux = null;
  if (linuxPlan) {
    const hasDebTool = hasDpkgDebFn();
    if (linuxPlan.requireDeb && !hasDebTool) {
      throw new Error('dpkg-deb is required for stamped Linux release packaging');
    }
    if (linuxPlan.requireShlibDeps && !hasDpkgShlibDepsFn()) {
      throw new Error('dpkg-shlibdeps is required for stamped Linux release packaging (install dpkg-dev)');
    }
    linux = {
      plan: linuxPlan,
      debFilename: hasDebTool ? linuxPlan.plannedDebFilename : null,
    };
  }
  const archiveName = linux
    ? (includeArchive ? linux.plan.plannedArchiveFilename : null)
    : (includeArchive && macosConfig ? macosArchiveFilename(profile, macosConfig.appIdentity) : null);
  if (!archiveName && !windows && !linux?.debFilename) {
    throw new Error(
      platform === 'linux'
        ? 'Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1 or install dpkg-deb'
        : 'Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1',
    );
  }

  return {
    platform,
    profile,
    cargo,
    outDir,
    archiveName,
    checksumManifestName,
    windows,
    linux,
    macosConfig,
  };
}

async function sha256File(filePath) {
  return createHash('sha256').update(await readFile(filePath)).digest('hex');
}

export async function normalizeLinuxStagingPermissions(staging) {
  await normalizeDirectoryPermissions(staging, new Set([
    join(staging, 'windshare'),
    join(staging, 'libwindshare_host.so'),
    join(staging, 'libwindshare_shell.so'),
    join(staging, 'install.sh'),
    join(staging, 'uninstall.sh'),
    join(staging, 'thunar-uca.py'),
  ]));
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
      'Remove a .deb with apt. For archives, run the installed uninstall.sh with sudo only for system installs.',
    );
  } else if (platform === 'darwin') {
    lines.push(
      'macOS: ./install.sh (current user ~/Applications) or sudo ./install.sh --system (/Applications) for Dock drag-and-drop, Finder Services, and CLI launcher.',
      'Remove with ./uninstall.sh.',
    );
  }
  return lines.join('\n') + '\n';
}

export function resolveStagingPaths(stagingParent, platform) {
  return {
    stagingParent,
    staging: platform === 'linux' ? join(stagingParent, LINUX_ARCHIVE_ROOT_DIR) : stagingParent,
  };
}

export async function buildDesktopArchiveCommand({ platform, archive, stagingParent, staging, env = process.env }) {
  if (platform === 'linux') {
    // Wrap Linux payloads in one fixed 0755 root directory so `tar -xzf` never scatters
    // files across the caller's working directory or alters its permissions.
    return {
      args: [
        '--owner=0', '--group=0', '--numeric-owner',
        '-czf', archive, '-C', stagingParent, '--', LINUX_ARCHIVE_ROOT_DIR,
      ],
      env,
    };
  }
  // Archive explicit top-level entries instead of `.` so extracting never overwrites
  // the target directory's permissions with mkdtemp's 0700 mode.
  const entries = (await readdir(staging)).sort((left, right) => left.localeCompare(right, 'en'));
  return {
    args: ['-czf', archive, '-C', staging, '--', ...entries],
    // Keep AppleDouble metadata out of the archive without changing the signing environment.
    env: platform === 'darwin' ? { ...env, COPYFILE_DISABLE: '1' } : env,
  };
}

export function verifyPackagedHost(executable, staging, run = spawnSync) {
  const { error, status, signal, stderr } = run(executable, ['--host-check'], {
    cwd: staging, timeout: HOST_CHECK_TIMEOUT_MS, encoding: 'utf8', stdio: ['ignore', 'ignore', 'pipe'],
  });
  if (!error && status === 0) return;

  const reason = [
    error?.message,
    status != null && `exit ${status}`,
    signal && `signal ${signal}`,
  ].filter(Boolean).join(', ');
  const detail = stderr?.trim().slice(-HOST_CHECK_STDERR_TAIL_CHARS);
  const message = `Packaged --host-check failed (${reason})`;
  throw new Error(detail ? `${message}\n${detail}` : message, error && { cause: error });
}

async function packageDesktop(plan) {
  const {
    platform,
    profile,
    cargo,
    outDir,
    archiveName,
    checksumManifestName,
    windows,
    linux,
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
  const { stagingParent, staging } = resolveStagingPaths(
    await mkdtemp(join(tmpdir(), 'windshare-desktop-stage-')),
    platform,
  );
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
    if (staging !== stagingParent) {
      await mkdir(staging, { mode: 0o755 });
    }
    let hostCheckExecutable = join(staging, executable);
    if (macosConfig) {
      const bundle = await buildMacosAppBundle({
        staging,
        desktopDir: desktop,
        cargo,
        executable: artifacts.executable,
        hostLibrary: artifacts.library,
        id: macosConfig.appIdentity,
        signingIdentity: macosConfig.signingIdentity,
      });
      await stageMacosInstaller(staging, macosConfig.appIdentity);
      hostCheckExecutable = bundle.executablePath;
    } else {
      await copyFile(artifacts.executable, hostCheckExecutable);
      for (const source of [artifacts.library, ...(artifacts.shell ? [artifacts.shell] : [])]) {
        await copyFile(source, join(staging, basename(source)));
      }
    }
    await stageLicenses(staging);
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
      prepareWindowsPayload(windows, staging);
    }

    if (linux) {
      if (!artifacts.shell) throw new Error('Cargo did not report the Linux Nautilus shell extension');
      const iconDirectory = join(staging, 'icons');
      const assets = spawnSync(cargo[0], [...cargo.slice(1), 'run', '--manifest-path', join(desktop, 'Cargo.toml'),
        '--locked', '-p', 'windshare-shell', '--example', 'package_assets', '--',
        '--linux', linux.plan.identity.appId, iconDirectory], { stdio: 'inherit', env: buildEnv });
      if (assets.error || assets.status !== 0) throw assets.error ?? new Error('Linux icon rendering failed');
      await stageLinuxInstaller(staging, linux.plan.identity);
      await normalizeLinuxStagingPermissions(staging);
    }

    verifyPackagedHost(hostCheckExecutable, staging);

    if (archiveName) {
      archive = join(outDir, archiveName);
      const { args: tarArgs, env: tarEnv } = await buildDesktopArchiveCommand({
        platform, archive, stagingParent, staging,
      });
      const tar = spawnSync('tar', tarArgs, { stdio: 'inherit', env: tarEnv });
      if (tar.error || tar.status !== 0) throw tar.error ?? new Error('Desktop archive failed');
      hash = await recordArtifactChecksum(archive);
    }

    if (windows) {
      const built = await buildWindowsInstaller({ ...windows, ...windowsTarget, staging, outputDir: outDir });
      installer = built.installerPath;
      installerSha256 = await recordArtifactChecksum(installer, built.filename);
    }

    if (linux?.debFilename) {
      deb = await buildDebPackage({
        staging,
        outputDir: outDir,
        id: linux.plan.identity,
        filename: linux.debFilename,
        requireShlibDeps: linux.plan.requireShlibDeps,
      });
      debSha256 = await recordArtifactChecksum(deb, linux.debFilename);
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
    await rm(stagingParent, { recursive: true, force: true });
  }

  console.log(JSON.stringify({
    ...(archive ? { archive, sha256: hash } : {}),
    ...(installer ? {
      installer,
      installerSha256,
      architecture: windowsTarget.config.architecture,
      payloadKind: windows.plan.payloadKind,
      signed: Boolean(windows.plan.signing),
      timestamped: Boolean(windows.plan.signing?.timestampUrl),
    } : {}),
    ...(deb ? { deb, debSha256 } : {}),
    ...(linux ? {
      architecture: linux.plan.identity.debArchitecture,
      channel: linux.plan.channel,
      version: linux.plan.identity.version,
    } : {}),
    ...(checksumManifestName ? { checksumManifest: join(outDir, checksumManifestName) } : {}),
  }));
}

if (import.meta.main) {
  await packageDesktop(resolveDesktopPackagingPlan());
}
