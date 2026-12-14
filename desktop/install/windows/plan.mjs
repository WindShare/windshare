import { resolveSigning } from './build/signing.mjs';
import { windowsChannelIdentity } from './metadata.mjs';

const INSTALL_CHANNELS = ['development', 'release'];
const DESKTOP_PROFILES = ['debug', 'release'];
const DEVELOPMENT_EPOCH = Date.UTC(2026, 0, 1);
const DAY_MS = 86_400_000;
// Two-second ticks keep the revision within a Windows 16-bit component.
const REVISION_MS = 2_000;

const CANONICAL_RELEASE_VERSION_PATTERN = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/u;
const WINDOWS_FOUR_PART_VERSION_PATTERN = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/u;
const MAX_WINDOWS_VERSION_COMPONENT = 65535;

function releaseVersionToWindowsVersion(releaseVersion) {
  if (typeof releaseVersion !== 'string') {
    throw new Error('Release version must be a string in vX.Y.Z format');
  }
  const match = CANONICAL_RELEASE_VERSION_PATTERN.exec(releaseVersion.trim());
  if (!match) {
    throw new Error(`Invalid release version "${releaseVersion}": expected canonical vX.Y.Z`);
  }
  const components = match.slice(1).map(Number);
  if (components.some(component => component > MAX_WINDOWS_VERSION_COMPONENT)) {
    throw new Error(`Release version "${releaseVersion}" exceeds Windows 16-bit version limit (0..65535)`);
  }
  return `${components[0]}.${components[1]}.${components[2]}.0`;
}

function validateWindowsFourPartVersion(version) {
  if (
    typeof version !== 'string' ||
    !WINDOWS_FOUR_PART_VERSION_PATTERN.test(version) ||
    version.split('.').some(n => Number(n) > MAX_WINDOWS_VERSION_COMPONENT)
  ) {
    throw new Error('Package version must have four components in 0..65535');
  }
  return version;
}

function resolveFourPartWindowsVersion({ packageVersion, releaseVersion }) {
  const fromPackage = packageVersion ? validateWindowsFourPartVersion(packageVersion) : null;
  const fromRelease = releaseVersion ? releaseVersionToWindowsVersion(releaseVersion) : null;
  if (fromPackage && fromRelease && fromPackage !== fromRelease) {
    throw new Error(
      `Conflicting WINDSHARE_PACKAGE_VERSION (${fromPackage}) and WINDSHARE_RELEASE_VERSION (${releaseVersion} -> ${fromRelease})`,
    );
  }
  return fromPackage ?? fromRelease ?? null;
}

function developmentVersion(now) {
  const days = Math.max(0, Math.floor((now - DEVELOPMENT_EPOCH) / DAY_MS));
  return validateWindowsFourPartVersion(`0.1.${days}.${Math.floor((now % DAY_MS) / REVISION_MS)}`);
}

function resolvePayload(channel, mode, signingThumbprint, publisher) {
  if (!mode && channel === 'release') {
    throw new Error('Release Windows packaging requires explicit WINDSHARE_WINDOWS_REGISTRATION_MODE ("classic" or "sparse-msix")');
  }
  if (!mode || mode === 'classic') {
    if (publisher) throw new Error('Classic Windows packaging does not accept WINDSHARE_PACKAGE_PUBLISHER');
    return { payloadKind: 'classic', publisher: null };
  }
  if (mode !== 'sparse-msix') throw new Error(`Unsupported Windows registration mode "${mode}"`);
  if (signingThumbprint && publisher) return { payloadKind: 'msix', publisher };
  if (channel === 'release' || signingThumbprint || publisher) {
    throw new Error('Signed sparse-msix packaging requires both WINDSHARE_SIGNING_THUMBPRINT and WINDSHARE_PACKAGE_PUBLISHER');
  }
  return { payloadKind: 'manifest', publisher: 'CN=WindShare Development' };
}

// Channel selects installation identity independently of Cargo optimizations.
// Only an official tag requires both the release channel and the release profile.
export function resolveWindowsPackagingPlan({
  channel = 'development',
  profile = 'release',
  registrationMode,
  releaseVersion,
  packageVersion,
  signingThumbprint,
  timestampUrl,
  publisher,
} = {}) {
  if (!INSTALL_CHANNELS.includes(channel)) throw new Error(`Unknown installation channel "${channel}"`);
  if (!DESKTOP_PROFILES.includes(profile)) throw new Error(`Unsupported desktop profile "${profile}"`);
  const tag = releaseVersion?.trim() || null;
  if (tag && channel !== 'release') {
    throw new Error('WINDSHARE_RELEASE_VERSION requires WINDSHARE_INSTALL_CHANNEL="release" (use WINDSHARE_PACKAGE_VERSION for development builds)');
  }
  if (tag && profile !== 'release') {
    throw new Error('Stamped Windows release packaging requires the "release" profile');
  }
  const thumbprint = signingThumbprint?.trim() || null;
  const payload = resolvePayload(channel, registrationMode?.trim(), thumbprint, publisher?.trim());
  const explicitVersion = resolveFourPartWindowsVersion({
    packageVersion: packageVersion?.trim(), releaseVersion: tag,
  });
  if (channel === 'release' && !explicitVersion) {
    throw new Error('Release packaging requires an explicit package version');
  }
  const version = explicitVersion ?? developmentVersion(Date.now());
  const identity = windowsChannelIdentity(channel);
  return {
    identity,
    payloadKind: payload.payloadKind,
    channel,
    profile,
    version,
    explicitVersion: explicitVersion !== null,
    releaseVersion: tag,
    displayVersion: tag ? tag.slice(1) : version,
    signing: resolveSigning(thumbprint, timestampUrl, tag),
    forTarget(architecture) {
      if (architecture !== 'x64' && architecture !== 'arm64') throw new Error('Unsupported Explorer architecture');
      const goArch = architecture === 'arm64' ? 'arm64' : 'amd64';
      // Only public identity and payload facts belong in the installed metadata.
      return {
        config: { ...identity, ...payload, version, channel, architecture },
        filename: installerFilename(tag, channel, profile, payload.payloadKind, goArch),
      };
    },
  };
}

function installerFilename(releaseVersion, channel, profile, payloadKind, goArch) {
  if (releaseVersion) return `windshare-desktop-${releaseVersion}-windows-${goArch}.exe`;
  const mode = payloadKind === 'classic' ? 'classic' : 'sparse-msix';
  if (channel === 'release') {
    return `windshare-desktop-release-windows-${goArch}-${profile}-${mode}.exe`;
  }
  const suffix = mode === 'classic' ? '' : '-sparse-msix';
  return `windshare-desktop-windows-${goArch}-${profile}${suffix}.exe`;
}
