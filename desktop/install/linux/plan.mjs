import { resolvePackagingReleaseContext } from '../plan-validation.mjs';
import { hasDpkgDeb, hasDpkgShlibDeps } from './build-deb.mjs';
import { linuxIdentity } from './entries.mjs';

// Keep dpkg's distribution codec. Level 6 avoids Ubuntu's slow high-ratio
// Zstandard default on disposable debug packages and is also valid for XZ.
const DEBUG_DEB_COMPRESSION_LEVEL = 6;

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
  const suffix = profile === 'debug' ? '-debug' : '';
  return `windshare-desktop-v${identity.version}-linux-${arch}${suffix}`;
}

export function resolveLinuxPackagingPlan({
  channel = 'development',
  profile = 'release',
  releaseVersion,
  packageVersion,
  architecture = 'x64',
  includeArchive = true,
  hasDpkgDebFn = hasDpkgDeb,
  hasDpkgShlibDepsFn = hasDpkgShlibDeps,
} = {}) {
  const { release } = resolvePackagingReleaseContext({
    platformLabel: 'Linux',
    channel,
    profile,
    releaseVersion,
  });
  const tag = release?.tag ?? null;
  const fromRelease = release?.version ?? null;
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

  const base = artifactBaseName(tag, channel, profile, identity);
  // Probe only after validating the request. Local archives can be built without Debian tools.
  const includeDeb = hasDpkgDebFn();
  if (release && !includeDeb) {
    throw new Error('dpkg-deb is required for stamped Linux release packaging');
  }
  if (release && !hasDpkgShlibDepsFn()) {
    throw new Error('dpkg-shlibdeps is required for stamped Linux release packaging (install dpkg-dev)');
  }
  if (!includeArchive && !includeDeb) {
    throw new Error('Desktop packaging has no enabled outputs: set WINDSHARE_DESKTOP_ARCHIVE=1 or install dpkg-deb');
  }
  return {
    identity,
    channel,
    profile,
    releaseVersion: tag,
    explicitVersion: explicitVersion !== null,
    archiveName: includeArchive ? `${base}.tar.gz` : null,
    deb: includeDeb ? {
      identity,
      filename: `${base}.deb`,
      compressionLevel: channel === 'development' && profile === 'debug' ? DEBUG_DEB_COMPRESSION_LEVEL : null,
      requireShlibDeps: release !== null,
    } : null,
  };
}
