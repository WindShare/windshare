import { createHash } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { buildDesktop } from './build.mjs';
import { writeWindowsManifests } from './install/windows/metadata.mjs';
import { resolveWindowsPackagingPlan } from './install/windows/plan.mjs';
import { buildWindowsInstaller, findInnoCompiler } from './install/windows/build-installer.mjs';
import { linuxIdentity, writeLinuxMeta, writeLinuxTemplates } from './install/linux/entries.mjs';
import { buildDebPackage, hasDpkgDeb } from './install/linux/build-deb.mjs';

const WIND_BUILD_INFO_PACKAGE = 'github.com/windshare/windshare/internal/buildinfo';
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
  hasDpkgDebFn = hasDpkgDeb,
} = {}) {
  const profile = argv[0] ?? 'release';
  if (!['debug', 'release'].includes(profile)) {
    throw new Error('Expected debug or release profile');
  }
  const cargo = argv.length > 1 ? argv.slice(1) : [...DEFAULT_CARGO_COMMAND];
  const channel = env.WINDSHARE_INSTALL_CHANNEL ?? 'development';
  const architecture = arch === 'arm64' ? 'arm64' : 'x64';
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
      releaseCommit: env.WINDSHARE_RELEASE_COMMIT,
      packageVersion: env.WINDSHARE_PACKAGE_VERSION,
      architecture,
      signingThumbprint: env.WINDSHARE_SIGNING_THUMBPRINT,
      publisher: env.WINDSHARE_PACKAGE_PUBLISHER,
    })
    : null;
  const linuxConfig = platform === 'linux'
    ? linuxIdentity({
      channel,
      version: env.WINDSHARE_PACKAGE_VERSION,
      architecture,
    })
    : null;

  // Validate required packaging tools and non-empty outputs before compiling Rust/Go so missing
  // prerequisites fail immediately rather than after a full build.
  let isccPath = null;
  if (platform === 'win32') {
    isccPath = findInnoCompilerFn(env);
    if (!isccPath) {
      throw new Error(
        'Inno Setup compiler (ISCC.exe) is required for Windows desktop packaging (install Inno Setup 6 or set WINDSHARE_ISCC)',
      );
    }
  }
  const includeDeb = platform === 'linux' && hasDpkgDebFn();
  if (!includeArchive && !isccPath && !includeDeb) {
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
    channel,
    architecture,
    outDir,
    includeArchive,
    includeDeb,
    checksumManifestName,
    windowsPlan,
    windowsConfig: windowsPlan?.config ?? null,
    linuxConfig,
    isccPath,
  };
}

async function sha256File(filePath) {
  return createHash('sha256').update(await readFile(filePath)).digest('hex');
}

function buildBundledWindCli(stagingDir, plan) {
  const destination = join(stagingDir, 'wind.exe');
  const args = ['build', '-trimpath', '-buildvcs=false'];
  const stamp = plan.releaseStamp;
  if (stamp) {
    const ldflags = [
      `-X ${WIND_BUILD_INFO_PACKAGE}.release=${stamp.version}`,
      `-X ${WIND_BUILD_INFO_PACKAGE}.commit=${stamp.commit}`,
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
    ...(stamp ? { GOENV: 'off', GOFLAGS: '' } : {}),
  };
  const build = spawnSync('go', args, { cwd: root, env, stdio: 'inherit' });
  if (build.error || build.status !== 0) {
    throw build.error ?? new Error(`Bundled wind CLI build failed (exit ${build.status})`);
  }
  const versionProbe = spawnSync(destination, ['--version'], { cwd: stagingDir, encoding: 'utf8', timeout: 15_000 });
  if (versionProbe.error || versionProbe.status !== 0) {
    throw versionProbe.error ?? new Error(`Bundled wind --version failed: ${versionProbe.stderr}`);
  }
  if (stamp) {
    if (versionProbe.stderr.length !== 0) {
      throw new Error(`Bundled wind --version wrote unexpected stderr: ${versionProbe.stderr}`);
    }
    const expected = `wind ${stamp.version} (${stamp.commit})`;
    if (versionProbe.stdout.trim() !== expected) {
      throw new Error(`Bundled wind version = "${versionProbe.stdout.trim()}", want "${expected}"`);
    }
  }
  return destination;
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
      'Installed via the WindShare Windows installer (.exe) with windshare.exe, wind.exe CLI, and File Explorer integration.',
      'Remove via Windows Settings (Installed apps).',
    );
  } else if (platform === 'linux') {
    lines.push(
      'Linux: ./install.sh (current user, including XFCE Thunar and Nautilus Scripts fallback) or sudo ./install.sh --system / .deb package (top-level GNOME Nautilus 43+ extension, Dolphin, and Nemo; no Thunar).',
      'Remove with uninstall.sh or apt.',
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
    windowsPlan,
    windowsConfig,
    linuxConfig,
    isccPath,
  } = plan;

  if (windowsPlan?.explicitVersion) {
    // Only export an explicit version to windshare-desktop's build.rs so stamped/release
    // builds embed exact PE FileVersion/ProductVersion while unstamped dev builds keep a
    // stable CARGO_PKG_VERSION and avoid busting Cargo's link cache every 2 seconds.
    process.env.WINDSHARE_PACKAGE_VERSION = windowsConfig.version;
  }

  const artifacts = await buildDesktop([
    ...cargo, 'build', '--workspace', '--manifest-path', join(desktop, 'Cargo.toml'), '--locked',
    '--jobs', process.env.CARGO_BUILD_JOBS ?? '2', ...(profile === 'release' ? ['--release'] : []),
  ]);
  const executable = basename(artifacts.executable);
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
    for (const source of [artifacts.executable, artifacts.library, ...(artifacts.shell ? [artifacts.shell] : [])]) {
      await copyFile(source, join(staging, basename(source)));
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

    if (platform === 'win32') {
      if (!artifacts.shell) throw new Error('Cargo did not report the Explorer DLL');
      buildBundledWindCli(staging, windowsPlan);
      const identityDirectory = join(staging, 'identity');
      await writeWindowsManifests(identityDirectory, windowsConfig);
      const isSparseMsix = windowsConfig.registrationMode === 'sparse-msix';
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
        '-Directory', staging,
      ];
      if (windowsPlan.signingThumbprint) {
        payloadPrepArgs.push('-SigningThumbprint', windowsPlan.signingThumbprint);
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

    const check = spawnSync(join(staging, executable), ['--host-check'], { cwd: staging, timeout: 60_000 });
    if (check.error || check.status !== 0) throw check.error ?? new Error('Packaged host check failed');

    if (includeArchive) {
      archive = join(outDir, `windshare-${platform}-${arch}-${profile}.tar.gz`);
      const tar = spawnSync('tar', ['-czf', archive, '-C', staging, '.'], { stdio: 'inherit' });
      if (tar.error || tar.status !== 0) throw tar.error ?? new Error('Desktop archive failed');
      hash = await recordArtifactChecksum(archive);
    }

    if (platform === 'win32') {
      const built = await buildWindowsInstaller({
        staging,
        outputDir: outDir,
        config: windowsConfig,
        releaseVersion: windowsPlan.releaseStamp?.version ?? null,
        displayVersion: windowsPlan.displayVersion,
        profile: windowsPlan.profile,
        signingThumbprint: windowsPlan.signingThumbprint,
        includeCli: true,
        isccPath,
      });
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
      registrationMode: windowsConfig.registrationMode,
      ...(windowsConfig.sparsePackageMode ? { sparsePackageMode: windowsConfig.sparsePackageMode } : {}),
      signed: Boolean(windowsPlan.signingThumbprint),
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
