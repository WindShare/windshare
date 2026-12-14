import { parseChecksumManifestName } from '../checksums.mjs';
import { resolvePackagingReleaseContext } from '../plan-validation.mjs';
import { AD_HOC_SIGNING_IDENTITY, runTool } from './signing.mjs';
import { macosIdentity } from './entries.mjs';

const MACH_O_TARGETS = new Map([['x86_64', 'amd64'], ['arm64', 'arm64']]);

// Node and Cargo can run under different architectures on the same Mac.
export function macosPayloadArchitecture({ executable, library }, run = runTool) {
  const inspect = path => run('lipo', ['-archs', path], 'inspect ' + path, true);
  const binaryCpu = inspect(executable);
  const libraryCpu = inspect(library);
  const arch = MACH_O_TARGETS.get(binaryCpu);
  if (!arch || binaryCpu !== libraryCpu) {
    throw new Error(`Expected matching single-architecture macOS binaries, got windshare=${binaryCpu}, host=${libraryCpu}`);
  }
  return arch;
}

export function resolveMacosPackagingPlan({ channel, profile, env }) {
  const { release } = resolvePackagingReleaseContext({
    platformLabel: 'macOS', channel, profile, releaseVersion: env.WINDSHARE_RELEASE_VERSION,
  });
  const packageVersion = env.WINDSHARE_PACKAGE_VERSION?.trim() || undefined;
  const appIdentity = macosIdentity({ channel, version: packageVersion ?? release?.version });
  if (release && release.version !== appIdentity.bundleVersion) {
    throw new Error('Conflicting WINDSHARE_PACKAGE_VERSION and WINDSHARE_RELEASE_VERSION');
  }

  const targets = Array.from(MACH_O_TARGETS.values(), arch => {
    const target = `darwin-${arch}`;
    const suffix = profile === 'debug' ? '-debug' : '';
    const artifactStem = appIdentity.channel === 'development'
      ? `windshare-desktop-dev-${target}-${profile}`
      : `windshare-desktop-v${appIdentity.bundleVersion}-${target}${suffix}`;
    return { arch, artifactStem, archiveName: `${artifactStem}.tar.gz` };
  });
  return {
    appIdentity,
    signingIdentity: env.WINDSHARE_MACOS_SIGN_IDENTITY?.trim() || AD_HOC_SIGNING_IDENTITY,
    targets,
    forPayload(artifacts, run) {
      const arch = macosPayloadArchitecture(artifacts, run);
      return targets.find(target => target.arch === arch);
    },
  };
}

export function resolveMacosDiskImagePlan(options, distribution, filenames) {
  if (distribution !== 'notarized' && distribution !== 'unnotarized') {
    throw new Error('Choose a macOS distribution: notarized or unnotarized');
  }
  const { appIdentity, targets } = resolveMacosPackagingPlan(options);
  const matches = targets.filter(target => filenames.includes(target.archiveName));
  if (matches.length !== 1) {
    throw new Error(`Expected exactly one archive in the input directory: ${targets.map(t => t.archiveName).join(' or ')}`);
  }
  const { arch, archiveName, artifactStem } = matches[0];
  // Mirrors derive download metadata from SHA256SUMS. Keep the status visible even off GitHub.
  const suffix = distribution === 'notarized' ? '' : '-unnotarized';
  return {
    appIdentity, arch, archiveName, distribution,
    imageName: `${artifactStem}${suffix}.dmg`,
    checksumManifestName: parseChecksumManifestName(options.env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST),
  };
}
