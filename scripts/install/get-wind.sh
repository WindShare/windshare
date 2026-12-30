#!/usr/bin/env sh
# Download, verify, and install a published WindShare CLI (`wind`) release archive.
set -eu
# Ignore interactive CDPATH search rules so relative `cd` calls stay anchored to
# the working directory and never print matched paths into command substitutions.
unset CDPATH

# Hosted frontend mirrors stamp DEFAULT_DOWNLOAD_BASE so installs resolve
# /latest and archives from that mirror without contacting GitHub; the
# repository copy leaves it empty to default to GitHub Releases.
DEFAULT_DOWNLOAD_BASE=""

CONNECT_TIMEOUT_SECS="15"
PROBE_MAX_TIME_SECS="20"
CHECKSUMS_MAX_TIME_SECS="30"
ARCHIVE_SPEED_TIME_SECS="30"
ARCHIVE_SPEED_LIMIT_BPS="1024"

REPO="${WINDSHARE_REPO:-WindShare/windshare}"
VERSION="${WINDSHARE_VERSION:-}"
INSTALL_DIR="${WINDSHARE_INSTALL_DIR:-}"
DOWNLOAD_BASE_EXPLICIT="0"
if [ -n "${WINDSHARE_DOWNLOAD_BASE:-}" ]; then
  DOWNLOAD_BASE_EXPLICIT="1"
fi
DOWNLOAD_BASE="${WINDSHARE_DOWNLOAD_BASE:-$DEFAULT_DOWNLOAD_BASE}"
LATEST_URL="${WINDSHARE_LATEST_URL:-}"
NO_MODIFY_PATH="${WINDSHARE_NO_MODIFY_PATH:-0}"

usage() {
  cat <<'EOF'
Usage: get-wind.sh [--version vX.Y.Z] [--dir <directory>] [--base-url <url>] [--no-modify-path]

Downloads the matching macOS or Linux wind release archive, verifies its
SHA-256 checksum against SHA256SUMS, installs wind into --dir
(default: $HOME/.local/bin), and adds --dir to your shell profile PATH
unless --no-modify-path (or WINDSHARE_NO_MODIFY_PATH=1) is set.
EOF
}

fail() {
  printf 'get-wind: %s\n' "$1" >&2
  exit 1
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version)
      [ "$#" -ge 2 ] || fail "--version requires a value"
      VERSION="$2"
      shift 2
      ;;
    --dir)
      [ "$#" -ge 2 ] || fail "--dir requires a value"
      INSTALL_DIR="$2"
      shift 2
      ;;
    --base-url)
      [ "$#" -ge 2 ] || fail "--base-url requires a value"
      DOWNLOAD_BASE="$2"
      DOWNLOAD_BASE_EXPLICIT="1"
      shift 2
      ;;
    --no-modify-path)
      NO_MODIFY_PATH="1"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      fail "unknown argument: $1"
      ;;
  esac
done

case "$NO_MODIFY_PATH" in
  ""|0|false) NO_MODIFY_PATH="0" ;;
  1|true) NO_MODIFY_PATH="1" ;;
  *) fail "invalid WINDSHARE_NO_MODIFY_PATH: $NO_MODIFY_PATH (expected 0, 1, false, or true)" ;;
esac

if [ -z "$INSTALL_DIR" ]; then
  [ -n "${HOME:-}" ] || fail "HOME is not set; pass --dir <directory>"
  INSTALL_DIR="${HOME%/}/.local/bin"
fi

command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"

detect_os() {
  if [ -n "${WINDSHARE_OS:-}" ]; then
    raw_os="$WINDSHARE_OS"
  else
    raw_os="$(uname -s)"
  fi
  case "$raw_os" in
    Darwin|darwin) printf 'darwin\n' ;;
    Linux|linux) printf 'linux\n' ;;
    *) fail "unsupported operating system: $raw_os (supported: darwin, linux)" ;;
  esac
}

detect_arch() {
  target_os="$1"
  if [ -n "${WINDSHARE_ARCH:-}" ]; then
    raw_arch="$WINDSHARE_ARCH"
  else
    raw_arch="$(uname -m)"
    # Install the native arm64 binary when a shell runs under Rosetta 2 on Apple Silicon.
    if [ "$target_os" = "darwin" ] && [ "$raw_arch" = "x86_64" ] && command -v sysctl >/dev/null 2>&1; then
      if [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || printf '0')" = "1" ]; then
        raw_arch="arm64"
      fi
    fi
  fi
  case "$raw_arch" in
    arm64|aarch64) printf 'arm64\n' ;;
    x86_64|amd64|x64) printf 'x64\n' ;;
    *) fail "unsupported CPU architecture: $raw_arch (supported: arm64, x64)" ;;
  esac
}

validate_repo() {
  case "$1" in
    ""|/*|*/|*/*/*) fail "invalid repository: $1 (expected owner/name)" ;;
    */*)
      owner="${1%%/*}"
      name="${1#*/}"
      case "$owner$name" in
        *[!A-Za-z0-9_.-]*) fail "invalid repository: $1 (expected owner/name)" ;;
      esac
      ;;
    *)
      fail "invalid repository: $1 (expected owner/name)"
      ;;
  esac
}

is_valid_version() {
  case "$1" in
    v*.*.*)
      # Confirm canonical vX.Y.Z without leading zeroes, matching release-ref.sh.
      rest="${1#v}"
      major="${rest%%.*}"
      tail="${rest#*.}"
      minor="${tail%%.*}"
      patch="${tail#*.}"
      for part in "$major" "$minor" "$patch"; do
        case "$part" in
          ""|*[!0-9]*|0?*) return 1 ;;
        esac
      done
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

validate_version() {
  is_valid_version "$1" || fail "invalid version: $1 (expected vX.Y.Z)"
}

resolve_latest_from_mirror() {
  mirror_latest_url="${1%/}/latest"
  candidate="$(curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --max-time "$PROBE_MAX_TIME_SECS" "$mirror_latest_url" 2>/dev/null | tr -d '\r\n')" || return 1
  if is_valid_version "$candidate"; then
    printf '%s\n' "$candidate"
    return 0
  fi
  return 1
}

resolve_latest_from_probe() {
  mirror_hint_base="${1:-}"
  if [ -n "$LATEST_URL" ]; then
    probe_url="$LATEST_URL"
  else
    validate_repo "$REPO"
    probe_url="https://github.com/${REPO}/releases/latest"
  fi
  effective_url="$(curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --max-time "$PROBE_MAX_TIME_SECS" -o /dev/null -w '%{url_effective}' "$probe_url")" || {
    if [ -n "$mirror_hint_base" ]; then
      fail "could not resolve latest release from ${mirror_hint_base%/}/latest or $probe_url; pass --version vX.Y.Z when using a mirror"
    fi
    fail "could not resolve latest release from $probe_url"
  }
  resolved="${effective_url##*/}"
  validate_version "$resolved"
  printf '%s\n' "$resolved"
}

compute_sha256() {
  file_path="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file_path" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file_path" | awk '{print $1}'
  else
    fail "sha256sum or shasum is required to verify the download"
  fi
}

select_cli_archive() {
  sums_file="$1"
  # The frontend, mirror and pinned release can be on different sides of the rename.
  # Only exact target names from the same checksum snapshot may become download paths.
  current="windshare-cli-${VERSION}-${OS}-${ARCH}.tar.gz"
  legacy_arch="$ARCH"
  if [ "$ARCH" = x64 ]; then legacy_arch=amd64; fi
  legacy="windshare-${VERSION}-${OS}-${legacy_arch}.tar.gz"
  ARCHIVE=""
  EXPECTED_SHA=""
  count=0
  cr="$(printf '\r')"
  while read -r digest filename extra || [ -n "${digest:-}" ]; do
    filename="${filename%"$cr"}"
    filename="${filename#\*}"
    case "$filename" in
      "$current"|"$legacy") ;;
      *) continue ;;
    esac
    [ -z "$extra" ] || fail "malformed SHA256SUMS entry for $filename"
    ARCHIVE="$filename"
    EXPECTED_SHA="$digest"
    count=$((count + 1))
  done < "$sums_file"
  [ "$count" -eq 1 ] || fail "SHA256SUMS does not contain a unique entry for wind $VERSION ($OS/$ARCH, matches=$count)"
  case "$EXPECTED_SHA" in
    *[!0-9a-f]*) fail "invalid SHA-256 digest in SHA256SUMS for $ARCHIVE" ;;
  esac
  [ "${#EXPECTED_SHA}" -eq 64 ] || fail "invalid SHA-256 length in SHA256SUMS for $ARCHIVE"
}

OS="$(detect_os)"
ARCH="$(detect_arch "$OS")"

if [ -t 2 ]; then
  printf 'Looking up wind for %s/%s...\n' "$OS" "$ARCH" >&2
fi

if [ -z "$VERSION" ]; then
  if [ -n "$DOWNLOAD_BASE" ] && [ -z "$LATEST_URL" ]; then
    if mirrored="$(resolve_latest_from_mirror "$DOWNLOAD_BASE")"; then
      VERSION="$mirrored"
    else
      mirror_hint="$DOWNLOAD_BASE"
      if [ "$DOWNLOAD_BASE_EXPLICIT" = "0" ]; then
        # Hosted copies fall back to GitHub Releases for both version and archive
        # when a freshly provisioned mirror has not published /downloads/latest yet.
        printf 'get-wind: warning: %s/latest unavailable; falling back to GitHub Releases\n' "${DOWNLOAD_BASE%/}" >&2
        DOWNLOAD_BASE=""
      fi
      VERSION="$(resolve_latest_from_probe "$mirror_hint")"
    fi
  else
    VERSION="$(resolve_latest_from_probe "$DOWNLOAD_BASE")"
  fi
else
  validate_version "$VERSION"
fi

if [ -z "$DOWNLOAD_BASE" ]; then
  validate_repo "$REPO"
  DOWNLOAD_BASE="https://github.com/${REPO}/releases/download"
fi
DOWNLOAD_BASE="${DOWNLOAD_BASE%/}"

CHECKSUMS_URL="${DOWNLOAD_BASE}/${VERSION}/SHA256SUMS"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/windshare-install.XXXXXXXX")"
STAGED_TARGET=""
cleanup() {
  [ -z "$STAGED_TARGET" ] || rm -f -- "$STAGED_TARGET"
  rm -rf -- "$TMP_DIR"
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --max-time "$CHECKSUMS_MAX_TIME_SECS" "$CHECKSUMS_URL" -o "$TMP_DIR/SHA256SUMS" || fail "failed to download $CHECKSUMS_URL"
select_cli_archive "$TMP_DIR/SHA256SUMS"
ARCHIVE_URL="${DOWNLOAD_BASE}/${VERSION}/${ARCHIVE}"
printf 'Downloading %s...\n' "$ARCHIVE_URL" >&2
if [ -t 2 ]; then
  # Interactive curl|sh keeps stderr attached to the user's TTY; show a compact
  # progress bar for humans while CI and automated tests stay quiet.
  curl -fL# --connect-timeout "$CONNECT_TIMEOUT_SECS" --speed-time "$ARCHIVE_SPEED_TIME_SECS" --speed-limit "$ARCHIVE_SPEED_LIMIT_BPS" "$ARCHIVE_URL" -o "$TMP_DIR/$ARCHIVE" || fail "failed to download $ARCHIVE_URL"
else
  curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --speed-time "$ARCHIVE_SPEED_TIME_SECS" --speed-limit "$ARCHIVE_SPEED_LIMIT_BPS" "$ARCHIVE_URL" -o "$TMP_DIR/$ARCHIVE" || fail "failed to download $ARCHIVE_URL"
fi

ACTUAL_SHA="$(compute_sha256 "$TMP_DIR/$ARCHIVE")"
if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
  fail "SHA-256 mismatch for $ARCHIVE (expected $EXPECTED_SHA, got $ACTUAL_SHA)"
fi

EXTRACT_DIR="$TMP_DIR/extract"
mkdir -p -- "$EXTRACT_DIR"
tar -xzf "$TMP_DIR/$ARCHIVE" -C "$EXTRACT_DIR"

BINARY="$EXTRACT_DIR/windshare-${VERSION}/wind"
if [ ! -f "$BINARY" ] || [ -L "$BINARY" ]; then
  fail "archive did not contain windshare-${VERSION}/wind"
fi

REQUESTED_INSTALL_DIR="$INSTALL_DIR"
while [ "$REQUESTED_INSTALL_DIR" != "/" ] && [ "${REQUESTED_INSTALL_DIR%/}" != "$REQUESTED_INSTALL_DIR" ]; do
  REQUESTED_INSTALL_DIR="${REQUESTED_INSTALL_DIR%/}"
done
mkdir -p -- "$INSTALL_DIR"
INSTALL_DIR="$(cd -- "$INSTALL_DIR" && pwd -P)"
# Write into the mktemp-allocated file instead of re-creating via `install` so
# unique O_EXCL ownership is preserved through atomic replacement.
STAGED_TARGET="$(mktemp "${INSTALL_DIR%/}/.wind.tmp.XXXXXXXX")"
cp -- "$BINARY" "$STAGED_TARGET"
chmod 0755 -- "$STAGED_TARGET"
mv -f -- "$STAGED_TARGET" "${INSTALL_DIR%/}/wind"
STAGED_TARGET=""

path_contains() {
  target="$1"
  case ":${PATH:-}:" in
    *":${target}:"*|*":${target}/:"*) return 0 ;;
    *) return 1 ;;
  esac
}

is_safe_profile_dir() {
  nl="$(printf '\nx')"
  nl="${nl%x}"
  case "$1" in
    *\"*|*\'*|*'$'*|*'`'*|*'\'*|*"$nl"*) return 1 ;;
    *) return 0 ;;
  esac
}

resolve_path_config() {
  dir="$1"
  shell_path="${SHELL:-}"
  shell_name="${shell_path##*/}"
  PROFILE_FILE=""
  PROFILE_DISPLAY=""
  PROFILE_KIND="posix"
  PATH_DIR_IS_SAFE="1"

  canonical_home=""
  if [ -n "${HOME:-}" ] && [ -d "$HOME" ]; then
    canonical_home="$(cd -- "$HOME" && pwd -P 2>/dev/null || printf '%s' "$HOME")"
  fi

  if [ -n "$canonical_home" ] && [ "$dir" = "${canonical_home%/}/.local/bin" ]; then
    DISPLAY_DIR="~/.local/bin"
    posix_path_expr='$HOME/.local/bin'
    fish_path_expr='$HOME/.local/bin'
  else
    DISPLAY_DIR="$dir"
    posix_path_expr="$dir"
    fish_path_expr="$dir"
    if ! is_safe_profile_dir "$dir"; then
      PATH_DIR_IS_SAFE="0"
    fi
  fi

  case "$shell_name" in
    fish)
      PROFILE_KIND="fish"
      if [ -n "${HOME:-}" ]; then
        if [ -n "${XDG_CONFIG_HOME:-}" ]; then
          PROFILE_FILE="${XDG_CONFIG_HOME%/}/fish/conf.d/wind.fish"
          PROFILE_DISPLAY="$PROFILE_FILE"
        else
          PROFILE_FILE="${HOME%/}/.config/fish/conf.d/wind.fish"
          PROFILE_DISPLAY="~/.config/fish/conf.d/wind.fish"
        fi
      fi
      ;;
    zsh)
      if [ -n "${ZDOTDIR:-}" ]; then
        PROFILE_FILE="${ZDOTDIR%/}/.zshrc"
        if [ -n "${HOME:-}" ] && [ "${ZDOTDIR%/}" = "${HOME%/}" ]; then
          PROFILE_DISPLAY="~/.zshrc"
        else
          PROFILE_DISPLAY="$PROFILE_FILE"
        fi
      elif [ -n "${HOME:-}" ]; then
        PROFILE_FILE="${HOME%/}/.zshrc"
        PROFILE_DISPLAY="~/.zshrc"
      fi
      ;;
    bash)
      if [ -n "${HOME:-}" ]; then
        if [ "$OS" = "darwin" ]; then
          # macOS terminals launch login shells that read the first existing file of
          # ~/.bash_profile, ~/.bash_login, and ~/.profile; creating ~/.bash_profile
          # unconditionally would shadow an existing ~/.bash_login or ~/.profile.
          PROFILE_FILE="${HOME%/}/.bash_profile"
          PROFILE_DISPLAY="~/.bash_profile"
          for profile_candidate in .bash_profile .bash_login .profile; do
            if [ -f "${HOME%/}/${profile_candidate}" ]; then
              PROFILE_FILE="${HOME%/}/${profile_candidate}"
              PROFILE_DISPLAY="~/${profile_candidate}"
              break
            fi
          done
        else
          PROFILE_FILE="${HOME%/}/.bashrc"
          PROFILE_DISPLAY="~/.bashrc"
        fi
      fi
      ;;
    sh|dash|ash|ksh)
      if [ -n "${HOME:-}" ]; then
        PROFILE_FILE="${HOME%/}/.profile"
        PROFILE_DISPLAY="~/.profile"
      fi
      ;;
  esac

  if [ "$PROFILE_KIND" = "fish" ]; then
    PATH_LINE="fish_add_path --path \"${fish_path_expr}\""
    ACTIVATE_CMD="$PATH_LINE"
    FISH_PERSIST_CMD="fish_add_path \"${fish_path_expr}\""
  else
    PATH_LINE="export PATH=\"${posix_path_expr}:\$PATH\""
    ACTIVATE_CMD="$PATH_LINE"
    FISH_PERSIST_CMD=""
  fi
}

print_path_hint() {
  dir="$1"
  if [ "$PATH_DIR_IS_SAFE" != "1" ]; then
    printf 'Add %s to your PATH manually.\n' "$dir"
    return
  fi
  if [ "$PROFILE_KIND" = "fish" ]; then
    printf 'Add %s to your PATH:\n  %s\n' "$dir" "$ACTIVATE_CMD"
    printf 'To persist across new shells:\n  %s\n' "$FISH_PERSIST_CMD"
    return
  fi
  printf 'Add %s to your PATH:\n  %s\n' "$dir" "$ACTIVATE_CMD"
  if [ -n "$PROFILE_DISPLAY" ]; then
    printf 'To persist across new shells:\n  echo '\''%s'\'' >> %s\n' "$PATH_LINE" "$PROFILE_DISPLAY"
  fi
}

configure_path() {
  dir="$1"
  resolve_path_config "$dir"
  if [ "$NO_MODIFY_PATH" = "1" ] || [ -z "$PROFILE_FILE" ] || [ "$PATH_DIR_IS_SAFE" != "1" ]; then
    print_path_hint "$dir"
    return 0
  fi
  if [ -d "$PROFILE_FILE" ]; then
    printf 'get-wind: warning: %s is a directory; skipping PATH update\n' "$PROFILE_DISPLAY" >&2
    print_path_hint "$dir"
    return 0
  fi
  if [ -f "$PROFILE_FILE" ] && grep -Fqx -- "$PATH_LINE" "$PROFILE_FILE" 2>/dev/null; then
    printf '%s is already configured in %s.\n' "$DISPLAY_DIR" "$PROFILE_DISPLAY"
    printf 'Restart your terminal or run:\n  %s\n' "$ACTIVATE_CMD"
    return 0
  fi
  profile_parent="${PROFILE_FILE%/*}"
  [ -n "$profile_parent" ] || profile_parent="/"
  if ! mkdir -p -- "$profile_parent" 2>/dev/null; then
    printf 'get-wind: warning: could not create %s; skipping PATH update\n' "$profile_parent" >&2
    print_path_hint "$dir"
    return 0
  fi
  if [ -e "$PROFILE_FILE" ] && [ ! -w "$PROFILE_FILE" ]; then
    printf 'get-wind: warning: %s is not writable; skipping PATH update\n' "$PROFILE_DISPLAY" >&2
    print_path_hint "$dir"
    return 0
  fi
  if ! (
    if [ -s "$PROFILE_FILE" ] && [ -n "$(tail -c 1 "$PROFILE_FILE" 2>/dev/null || true)" ]; then
      printf '\n' >> "$PROFILE_FILE"
    fi
    printf '%s\n' "$PATH_LINE" >> "$PROFILE_FILE"
  ) 2>/dev/null; then
    printf 'get-wind: warning: could not update %s; skipping PATH update\n' "$PROFILE_DISPLAY" >&2
    print_path_hint "$dir"
    return 0
  fi
  printf 'Added %s to PATH in %s.\n' "$DISPLAY_DIR" "$PROFILE_DISPLAY"
  printf 'Restart your terminal or run:\n  %s\n' "$ACTIVATE_CMD"
}

printf 'Installed %s/wind (%s, %s/%s).\n' "${INSTALL_DIR%/}" "$VERSION" "$OS" "$ARCH"
if ! path_contains "$INSTALL_DIR" && ! path_contains "$REQUESTED_INSTALL_DIR"; then
  configure_path "$INSTALL_DIR"
fi
