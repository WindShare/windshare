import { parseChecksumManifestName } from '../checksums.mjs';
import { resolvePackagingReleaseContext } from '../plan-validation.mjs';
import { AD_HOC_SIGNING_IDENTITY } from './signing.mjs';
import { macosIdentity } from './entries.mjs';

export function resolveMacosPackagingPlan({ channel, profile, architecture, env }) {
  const { release } = resolvePackagingReleaseContext({
    platformLabel: 'macOS', channel, profile, releaseVersion: env.WINDSHARE_RELEASE_VERSION,
  });
  const packageVersion = env.WINDSHARE_PACKAGE_VERSION?.trim() || undefined;
  const appIdentity = macosIdentity({ channel, architecture, version: packageVersion ?? release?.version });
  if (release && release.version !== appIdentity.bundleVersion) {
    throw new Error('Conflicting WINDSHARE_PACKAGE_VERSION and WINDSHARE_RELEASE_VERSION');
  }

  // Node names Intel Macs x64. The release manifest uses the same amd64 spelling as the CLI.
  const arch = appIdentity.architecture === 'x64' ? 'amd64' : 'arm64';
  const target = `darwin-${arch}`;
  const suffix = profile === 'debug' ? '-debug' : '';
  const base = appIdentity.channel === 'development'
    ? `windshare-desktop-dev-${target}-${profile}`
    : `windshare-desktop-v${appIdentity.bundleVersion}-${target}${suffix}`;
  return {
    appIdentity,
    arch,
    archiveName: `${base}.tar.gz`,
    artifactStem: base,
    signingIdentity: env.WINDSHARE_MACOS_SIGN_IDENTITY?.trim() || AD_HOC_SIGNING_IDENTITY,
  };
}

export function resolveMacosDiskImagePlan(options, distribution) {
  const { appIdentity, arch, archiveName, artifactStem } = resolveMacosPackagingPlan(options);
  if (distribution !== 'notarized' && distribution !== 'unnotarized') {
    throw new Error('Choose a macOS distribution: notarized or unnotarized');
  }
  // Mirrors derive download metadata from SHA256SUMS. Keep the status visible even off GitHub.
  const suffix = distribution === 'notarized' ? '' : '-unnotarized';
  return {
    appIdentity, arch, archiveName, distribution,
    imageName: `${artifactStem}${suffix}.dmg`,
    archiveManifest: parseChecksumManifestName(options.env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST),
    imageManifest: `SHA256SUMS-desktop-macos-${arch}`,
  };
}
