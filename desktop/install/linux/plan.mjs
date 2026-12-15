import { resolvePackagingReleaseContext } from '../plan-validation.mjs';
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
  const stampedRelease = release !== null;
  return {
    identity,
    channel,
    profile,
    releaseVersion: tag,
    explicitVersion: explicitVersion !== null,
    plannedArchiveFilename: `${base}.tar.gz`,
    plannedDebFilename: `${base}.deb`,
    debCompressionLevel: channel === 'development' && profile === 'debug' ? DEBUG_DEB_COMPRESSION_LEVEL : null,
    requireDeb: stampedRelease,
    requireShlibDeps: stampedRelease,
  };
}
