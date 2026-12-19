import { parseChecksumManifestName } from '../checksums.mjs';
import { resolvePackagingReleaseContext } from '../plan-validation.mjs';
import { AD_HOC_SIGNING_IDENTITY, runTool } from './signing.mjs';
import { macosBundleVersions, macosChannelIdentity } from './entries.mjs';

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

const DAY_MS = 86_400_000;
const DEVELOPMENT_EPOCH = Date.UTC(2026, 0, 1);
const DEVELOPMENT_TICK_MS = 2_000;

function developmentVersions() {
  const now = Date.now();
  const days = Math.max(0, Math.floor((now - DEVELOPMENT_EPOCH) / DAY_MS));
  const tick = Math.floor((now % DAY_MS) / DEVELOPMENT_TICK_MS);
  return macosBundleVersions(`0.1.${days}.${tick}`);
}

// A development archive has a stable name even when its build number is unknown to the caller.
function resolveArchiveRequest({ channel, profile, env }) {
  const context = resolvePackagingReleaseContext({
    platformLabel: 'macOS', channel, profile, releaseVersion: env.WINDSHARE_RELEASE_VERSION,
  });
  const app = macosChannelIdentity(context.channel);
  const version = env.WINDSHARE_PACKAGE_VERSION?.trim() || context.release?.version;
  if (app.channel === 'release' && !version) {
    throw new Error('Release packaging requires an explicit package version');
  }
  const expectedVersions = version ? macosBundleVersions(version.replace(/^v/u, '')) : null;
  if (context.release && context.release.version !== expectedVersions.bundleVersion) {
    throw new Error('Conflicting WINDSHARE_PACKAGE_VERSION and WINDSHARE_RELEASE_VERSION');
  }

  const targets = Array.from(MACH_O_TARGETS.values(), arch => {
    const target = `darwin-${arch}`;
    const suffix = context.profile === 'debug' ? '-debug' : '';
    const artifactStem = app.channel === 'development'
      ? `windshare-desktop-dev-${target}-${context.profile}`
      : `windshare-desktop-v${expectedVersions.bundleVersion}-${target}${suffix}`;
    return { arch, artifactStem, archiveName: `${artifactStem}.tar.gz` };
  });
  return { app, expectedVersions, targets };
}

export function resolveMacosPackagingPlan(options) {
  const { app, expectedVersions, targets } = resolveArchiveRequest(options);
  return {
    appIdentity: { ...app, ...(expectedVersions ?? developmentVersions()) },
    signingIdentity: options.env.WINDSHARE_MACOS_SIGN_IDENTITY?.trim() || AD_HOC_SIGNING_IDENTITY,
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
  const request = resolveArchiveRequest(options);
  const matches = request.targets.filter(target => filenames.includes(target.archiveName));
  if (matches.length !== 1) {
    const names = request.targets.map(target => target.archiveName);
    throw new Error(`Expected exactly one archive in the input directory: ${names.join(' or ')}`);
  }
  return diskImagePlan(request, matches[0], distribution, options.env);
}

// Recovery has no input archive. Derive the expected name and CPU from the release matrix,
// independently of any filenames or metadata bundled with the signed image.
export function resolveNotarizationPlan(env) {
  if (env.WINDSHARE_INSTALL_CHANNEL !== 'release' || !env.WINDSHARE_RELEASE_VERSION?.trim()
    || env.MACOS_DISTRIBUTION !== 'notarized') {
    throw new Error('Notarization requires a stamped, notarized macOS release');
  }
  const request = resolveArchiveRequest({ channel: 'release', profile: 'release', env });
  const target = request.targets.find(({ arch }) => arch === env.ARCH);
  if (!target) throw new Error('Unknown notarization architecture');
  if (!/^[0-9a-f]{40}$/u.test(env.RELEASE_COMMIT_SHA) || !/^[1-9][0-9]*$/u.test(env.GITHUB_RUN_ID)) {
    throw new Error('Expected a release commit SHA and GitHub Actions run ID');
  }
  return {
    ...diskImagePlan(request, target, 'notarized', env),
    // GitHub preserves this identity across attempts, but not a fresh dispatch.
    submissionIdentity: {
      version: env.WINDSHARE_RELEASE_VERSION, commitSha: env.RELEASE_COMMIT_SHA,
      arch: target.arch, runId: env.GITHUB_RUN_ID,
    },
  };
}

function diskImagePlan({ app, expectedVersions }, { arch, archiveName, artifactStem }, distribution, env) {
  // Mirrors derive download metadata from SHA256SUMS. Keep the status visible even off GitHub.
  const suffix = distribution === 'notarized' ? '' : '-unnotarized';
  const imageName = `${artifactStem}${suffix}.dmg`;
  const checksumManifestName = parseChecksumManifestName(env.WINDSHARE_DESKTOP_CHECKSUM_MANIFEST);
  if (checksumManifestName?.toLowerCase() === imageName.toLowerCase()) {
    throw new Error('DMG output would overwrite the checksum manifest');
  }
  return {
    expectedApp: app, expectedBundleVersion: expectedVersions?.bundleVersion ?? null,
    arch, archiveName, distribution, imageName, checksumManifestName,
  };
}
