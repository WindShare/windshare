import { linuxIdentity } from './entries.mjs';

const INSTALL_CHANNELS = ['development', 'release'];
const DESKTOP_PROFILES = ['debug', 'release'];
const CANONICAL_RELEASE_VERSION_PATTERN = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/u;

function parseReleaseVersion(raw) {
  if (typeof raw !== 'string') {
    throw new Error('Release version must be a string in vX.Y.Z format');
  }
  const tag = raw.trim();
  if (!CANONICAL_RELEASE_VERSION_PATTERN.test(tag)) {
    throw new Error(`Invalid release version "${raw}": expected canonical vX.Y.Z`);
  }
  return tag;
}

function artifactBaseName(releaseVersion, channel, profile, identity) {
  const arch = identity.debArchitecture;
  if (releaseVersion) {
    return `windshare-desktop-${releaseVersion}-linux-${arch}`;
  }
  // Generated development versions change every two seconds; keep one stable local filename
  // while DEBIAN/control still carries the fresh monotonic version for apt/dpkg upgrades.
  if (channel === 'development') {
    return `windshare-desktop-dev-linux-${arch}-${profile}`;
  }
  // Reserve canonical `windshare-desktop-vX.Y.Z-linux-<arch>` strictly for stamped releases
  // that enforce dpkg-deb and dpkg-shlibdeps; unstamped local release builds stay distinct
  // while still differentiating versions and debug/release profiles.
  const suffix = profile === 'debug' ? '-debug' : '';
  return `windshare-desktop-release-v${identity.version}-linux-${arch}${suffix}`;
}

export function resolveLinuxPackagingPlan({
  channel = 'development',
  profile = 'release',
  releaseVersion,
  packageVersion,
  architecture = 'x64',
  includeArchive = true,
  hasDpkgDeb = false,
  hasDpkgShlibDeps = false,
} = {}) {
  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  const trimmedTag = releaseVersion?.trim() || null;
  if (trimmedTag && channel !== 'release') {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION requires WINDSHARE_INSTALL_CHANNEL="release" (use WINDSHARE_PACKAGE_VERSION for development builds)',
    );
  }
  if (trimmedTag && profile !== 'release') {
    throw new Error('Stamped Linux release packaging requires the "release" profile');
  }
  const tag = trimmedTag ? parseReleaseVersion(trimmedTag) : null;
  const fromRelease = tag ? tag.slice(1) : null;
  const fromPackage = packageVersion?.trim() || null;
  if (fromPackage && fromRelease && fromPackage !== fromRelease) {
    throw new Error(
      `Conflicting WINDSHARE_PACKAGE_VERSION (${fromPackage}) and WINDSHARE_RELEASE_VERSION (${tag} -> ${fromRelease})`,
    );
  }

  const explicitVersion = fromPackage ?? fromRelease ?? null;
  const identity = linuxIdentity({
    channel,
    version: explicitVersion ?? undefined,
    architecture,
  });

  if (tag && !hasDpkgDeb) {
    throw new Error('dpkg-deb is required for stamped Linux release packaging');
  }
  if (tag && !hasDpkgShlibDeps) {
    throw new Error('dpkg-shlibdeps is required for stamped Linux release packaging (install dpkg-dev)');
  }
  const includeDeb = Boolean(hasDpkgDeb);
  if (!includeArchive && !includeDeb) {
    throw new Error(
      'Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1 or install dpkg-deb',
    );
  }

  const base = artifactBaseName(tag, channel, profile, identity);
  return {
    identity,
    channel,
    profile,
    releaseVersion: tag,
    explicitVersion: explicitVersion !== null,
    archiveFilename: includeArchive ? `${base}.tar.gz` : null,
    debFilename: includeDeb ? `${base}.deb` : null,
    requireShlibDeps: tag !== null,
  };
}
