// Allowlist minimal OS runtime variables rather than copying process.env with a
// denylist so CI metadata (e.g. GITHUB_ACTIONS) and ambient deployment secrets
// cannot leak into isolated preflight tests or offline bundle smoke checks.
export const OS_RUNTIME_ENV_KEYS = Object.freeze([
  'PATH',
  'PATHEXT',
  'HOME',
  'USERPROFILE',
  'HOMEDRIVE',
  'HOMEPATH',
  'APPDATA',
  'LOCALAPPDATA',
  'XDG_CONFIG_HOME',
  'XDG_CACHE_HOME',
  'XDG_DATA_HOME',
  'TMPDIR',
  'TMP',
  'TEMP',
  'SystemRoot',
  'WINDIR',
  'ComSpec',
  'USER',
  'USERNAME',
  'LOGNAME',
  'TZ',
  'LANG',
  'LC_ALL',
]);

const ALLOWED_UPPER_KEYS = new Set(OS_RUNTIME_ENV_KEYS.map(key => key.toUpperCase()));

export function isolatedChildEnv(overrides = {}, baseEnv = process.env) {
  const env = {};
  const overrideUpperKeys = new Set(Object.keys(overrides).map(key => key.toUpperCase()));
  for (const [key, value] of Object.entries(baseEnv)) {
    if (value === undefined) continue;
    const upper = key.toUpperCase();
    // Drop base entries shadowed by overrides (case-insensitively) so Windows
    // Path/PATH casing differences never leave duplicate conflicting keys.
    if (!ALLOWED_UPPER_KEYS.has(upper) || overrideUpperKeys.has(upper)) continue;
    env[key] = value;
  }
  for (const [key, value] of Object.entries(overrides)) {
    if (value === undefined) continue;
    env[key] = value;
  }
  return env;
}
