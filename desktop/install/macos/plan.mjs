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
  return diskImagePlan(appIdentity, matches[0], distribution, options.env);
}

// Recovery has no input archive. Derive the expected name and CPU from the release matrix,
// independently of any filenames or metadata bundled with the signed image.
export function resolveNotarizationPlan(env) {
  if (env.WINDSHARE_INSTALL_CHANNEL !== 'release' || !env.WINDSHARE_RELEASE_VERSION?.trim()
    || env.MACOS_DISTRIBUTION !== 'notarized') {
    throw new Error('Notarization requires a stamped, notarized macOS release');
  }
  const { appIdentity, targets } = resolveMacosPackagingPlan({ channel: 'release', profile: 'release', env });
  const target = targets.find(({ arch }) => arch === env.ARCH);
  if (!target) throw new Error('Unknown notarization architecture');
  if (!/^[0-9a-f]{40}$/u.test(env.RELEASE_COMMIT_SHA) || !/^[1-9][0-9]*$/u.test(env.GITHUB_RUN_ID)) {
    throw new Error('Expected a release commit SHA and GitHub Actions run ID');
  }
  return {
    ...diskImagePlan(appIdentity, target, 'notarized', env),
    version: env.WINDSHARE_RELEASE_VERSION,
    commitSha: env.RELEASE_COMMIT_SHA,
    runId: env.GITHUB_RUN_ID,
  };
}

function diskImagePlan(appIdentity, { arch, archiveName, artifactStem }, distribution, env) {
  // Mirrors derive download metadata from SHA256SUMS. Keep the status visible even off GitHub.
  const suffix = distribution === 'notarized' ? '' : '-unnotarized';
  const imageName = `${artifactStem}${suffix}.dmg`;
  const checksumManifestName = parseChecksumManifestName(env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST);
  if (checksumManifestName?.toLowerCase() === imageName.toLowerCase()) {
    throw new Error('DMG output would overwrite the checksum manifest');
  }
  return { appIdentity, arch, archiveName, distribution, imageName, checksumManifestName };
}
