export const INSTALL_CHANNELS = Object.freeze(['development', 'release']);
export const DESKTOP_PROFILES = Object.freeze(['debug', 'release']);
export const CANONICAL_RELEASE_VERSION_PATTERN = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/u;

export function parseCanonicalReleaseVersion(raw) {
  if (typeof raw !== 'string') {
    throw new Error('Release version must be a string in vX.Y.Z format');
  }
  const tag = raw.trim();
  const match = CANONICAL_RELEASE_VERSION_PATTERN.exec(tag);
  if (!match) {
    throw new Error(`Invalid release version "${raw}": expected canonical vX.Y.Z`);
  }
  return {
    tag,
    version: tag.slice(1),
    components: match.slice(1).map(Number),
  };
}

// Validate cross-platform channel/profile inputs and stamped-release invariants before
// platform-specific version syntax or host tool checks run.
export function resolvePackagingReleaseContext({
  platformLabel = 'desktop',
  channel = 'development',
  profile = 'release',
  releaseVersion,
} = {}) {
  if (!INSTALL_CHANNELS.includes(channel)) {
    throw new Error(`Unknown installation channel "${channel}"`);
  }
  if (!DESKTOP_PROFILES.includes(profile)) {
    throw new Error(`Unsupported desktop profile "${profile}"`);
  }
  if (releaseVersion !== undefined && releaseVersion !== null && typeof releaseVersion !== 'string') {
    throw new Error('Release version must be a string in vX.Y.Z format');
  }
  const trimmedTag = releaseVersion?.trim() || null;
  if (trimmedTag && channel !== 'release') {
    throw new Error(
      'WINDSHARE_RELEASE_VERSION requires WINDSHARE_INSTALL_CHANNEL="release" (use WINDSHARE_PACKAGE_VERSION for development builds)',
    );
  }
  if (trimmedTag && profile !== 'release') {
    throw new Error(`Stamped ${platformLabel} release packaging requires the "release" profile`);
  }
  return {
    channel,
    profile,
    release: trimmedTag ? parseCanonicalReleaseVersion(releaseVersion) : null,
  };
}
