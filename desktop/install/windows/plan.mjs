import {
  WINDOWS_REGISTRATION_MODES,
  releaseVersionToWindowsVersion,
  resolveFourPartWindowsVersion,
  windowsPackageMetadata,
} from './metadata.mjs';

const INSTALL_CHANNELS = Object.freeze(['development', 'release']);
const DESKTOP_PROFILES = Object.freeze(['debug', 'release']);
const WINDOWS_GO_ARCHES = Object.freeze(['amd64', 'arm64']);
const CANONICAL_COMMIT_PATTERN = /^[0-9a-f]{40}$/u;

function trimOrNull(value) {
  if (typeof value !== 'string') return null;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : null;
}

export function windowsInstallerFilename({
  releaseVersion,
  goArch,
  profile,
  channel = 'development',
  registrationMode = 'classic',
}) {
  if (!WINDOWS_GO_ARCHES.includes(goArch)) {
    throw new Error(`Unsupported Windows installer architecture "${goArch}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  const resolvedMode = registrationMode ?? 'classic';
  if (!WINDOWS_REGISTRATION_MODES.includes(resolvedMode)) {
    throw new Error(`Unsupported Windows registration mode "${resolvedMode}"`);
  }
  const normalizedRelease = releaseVersion === undefined || releaseVersion === null
    ? null
    : (typeof releaseVersion === 'string' ? trimOrNull(releaseVersion) : releaseVersion);
  if (normalizedRelease !== null) {
    releaseVersionToWindowsVersion(normalizedRelease);
    if (channel !== 'release') {
      throw new Error(
        'Official Windows release installer filename requires channel "release" (use WINDSHARE_PACKAGE_VERSION for development builds)',
      );
    }
    if (profile !== 'release') {
      throw new Error(
        `Official Windows release installer filename requires Cargo "release" profile, got "${profile}"`,
      );
    }
    return `windshare-desktop-${normalizedRelease}-windows-${goArch}.exe`;
  }
  if (channel === 'release') {
    return `windshare-desktop-release-windows-${goArch}-${profile}-${resolvedMode}.exe`;
  }
  const suffixParts = [goArch, profile];
  if (resolvedMode === 'sparse-msix') {
    suffixParts.push('sparse-msix');
  }
  return `windshare-desktop-windows-${suffixParts.join('-')}.exe`;
}

/**
 * Resolves the Windows packaging plan from explicit environment configuration.
 *
 * Channel (`development` | `release`), OS shell registration mode
 * (`classic` | `sparse-msix`), and Authenticode code signing
 * (`WINDSHARE_SIGNING_THUMBPRINT`) are orthogonal axes:
 * - Release builds require an explicit `registrationMode` so a missing signing
 *   configuration can never silently downgrade a `sparse-msix` release to `classic`.
 * - `classic` registers per-user HKCU COM Explorer integration (Windows 10/11) and
 *   accepts an optional `WINDSHARE_SIGNING_THUMBPRINT` to Authenticode-sign payload
 *   binaries and the setup `.exe`. It rejects `WINDSHARE_PACKAGE_PUBLISHER` because
 *   package publisher identity is MSIX-only (which also catches misconfigured
 *   `sparse-msix` release environments).
 * - Stamped release builds (`WINDSHARE_RELEASE_VERSION` + `WINDSHARE_RELEASE_COMMIT`)
 *   are restricted to `channel="release"` and `profile="release"` as an atomic pair
 *   so the installer filename, Inno metadata, `windshare.exe` PE metadata, and bundled
 *   `wind.exe --version` always report one unified identity. Unstamped release-channel
 *   or development builds can still pin a four-part version via `WINDSHARE_PACKAGE_VERSION`.
 * - Development builds default to `classic` (works on Windows 10/11 without Developer
 *   Mode or certificates) and allow explicit `sparse-msix` when testing Windows 11
 *   package identity and Windows Share Target integration:
 *   - without signing credentials: `development-manifest` (loose `AppxManifest.xml`
 *     registration under Developer Mode, no temporary cert or `identity.msix`).
 *   - with paired `WINDSHARE_SIGNING_THUMBPRINT` + `WINDSHARE_PACKAGE_PUBLISHER`:
 *     `signed-msix` (signs binaries, `identity.msix`, and setup `.exe`, and registers
 *     `identity.msix` directly on the development channel).
 */
export function resolveWindowsPackagingPlan({
  channel = 'development',
  profile = 'release',
  registrationMode = null,
  releaseVersion = null,
  releaseCommit = null,
  packageVersion = null,
  architecture = 'x64',
  signingThumbprint = null,
  publisher = null,
} = {}) {
  const trimmedMode = trimOrNull(registrationMode);
  const trimmedRelease = trimOrNull(releaseVersion);
  const trimmedCommit = trimOrNull(releaseCommit);
  const trimmedPackageVersion = trimOrNull(packageVersion);
  const trimmedThumbprint = trimOrNull(signingThumbprint);
  const trimmedPublisher = trimOrNull(publisher);

  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  if (channel !== 'release' && (trimmedRelease || trimmedCommit)) {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION and WINDSHARE_RELEASE_COMMIT require WINDSHARE_INSTALL_CHANNEL="release" (use WINDSHARE_PACKAGE_VERSION to pin a development build version)',
    );
  }
  if (trimmedCommit && !CANONICAL_COMMIT_PATTERN.test(trimmedCommit)) {
    throw new Error('WINDSHARE_RELEASE_COMMIT must be a 40-character lowercase hex SHA');
  }

  let resolvedMode = trimmedMode;
  if (resolvedMode !== null) {
    if (!WINDOWS_REGISTRATION_MODES.includes(resolvedMode)) {
      throw new Error(`Unsupported Windows registration mode "${resolvedMode}"`);
    }
  } else if (channel === 'release') {
    throw new Error(
      'Release Windows packaging requires explicit WINDSHARE_WINDOWS_REGISTRATION_MODE ("classic" or "sparse-msix")',
    );
  } else {
    resolvedMode = 'classic';
  }

  if (resolvedMode === 'classic' && trimmedPublisher) {
    throw new Error(
      'Classic Windows packaging does not accept WINDSHARE_PACKAGE_PUBLISHER (publisher is only used for sparse-msix package identity)',
    );
  }
  const hasSigningPair = Boolean(trimmedThumbprint && trimmedPublisher);
  const hasPartialSigning = Boolean(trimmedThumbprint) !== Boolean(trimmedPublisher);
  if (channel === 'release' && resolvedMode === 'sparse-msix' && !hasSigningPair) {
    throw new Error(
      'Signed sparse-msix release packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
    );
  }
  if (resolvedMode === 'sparse-msix' && hasPartialSigning) {
    throw new Error(
      'Signed sparse-msix packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER',
    );
  }
  const sparsePackageMode = resolvedMode === 'sparse-msix'
    ? (hasSigningPair ? 'signed-msix' : 'development-manifest')
    : undefined;

  if (trimmedRelease && !trimmedCommit) {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION requires WINDSHARE_RELEASE_COMMIT (40-character lowercase hex SHA) so the installer, windshare.exe, and bundled wind.exe carry one unified release version',
    );
  }
  if (trimmedCommit && !trimmedRelease) {
    throw new Error(
      'WINDSHARE_RELEASE_COMMIT requires WINDSHARE_RELEASE_VERSION (vX.Y.Z); omit both and use WINDSHARE_PACKAGE_VERSION for unstamped release-channel builds',
    );
  }
  if (trimmedRelease && profile !== 'release') {
    throw new Error(
      `Stamped Windows release packaging (WINDSHARE_RELEASE_VERSION=${trimmedRelease}) requires the "release" profile, got "${profile}"`,
    );
  }

  const derivedVersion = resolveFourPartWindowsVersion({
    packageVersion: trimmedPackageVersion,
    releaseVersion: trimmedRelease,
  });

  const config = windowsPackageMetadata({
    channel,
    publisher: sparsePackageMode === 'signed-msix' ? trimmedPublisher : undefined,
    version: derivedVersion ?? undefined,
    architecture,
    registrationMode: resolvedMode,
    sparsePackageMode,
  });

  const releaseStamp = trimmedRelease
    ? Object.freeze({ version: trimmedRelease, commit: trimmedCommit })
    : null;
  const displayVersion = releaseStamp ? releaseStamp.version.slice(1) : config.version;

  return {
    config,
    profile,
    explicitVersion: derivedVersion !== null,
    releaseStamp,
    displayVersion,
    signingThumbprint: trimmedThumbprint,
  };
}
