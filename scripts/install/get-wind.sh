#!/usr/bin/env sh
# Download, verify, and install a published WindShare CLI (`wind`) release archive.
set -eu

# Hosted frontend mirrors stamp DEFAULT_DOWNLOAD_BASE so installs resolve
# /latest and archives from that mirror without contacting GitHub; the
# repository copy leaves it empty to default to GitHub Releases.
DEFAULT_DOWNLOAD_BASE=""

CONNECT_TIMEOUT_SECS="15"
PROBE_MAX_TIME_SECS="20"
CHECKSUMS_MAX_TIME_SECS="30"

REPO="${WINDSHARE_REPO:-WindShare/windshare}"
VERSION="${WINDSHARE_VERSION:-}"
INSTALL_DIR="${WINDSHARE_INSTALL_DIR:-}"
DOWNLOAD_BASE="${WINDSHARE_DOWNLOAD_BASE:-$DEFAULT_DOWNLOAD_BASE}"
LATEST_URL="${WINDSHARE_LATEST_URL:-}"

usage() {
  cat <<'EOF'
Usage: get-wind.sh [--version vX.Y.Z] [--dir <directory>] [--base-url <url>]

Downloads the matching macOS or Linux wind release archive, verifies its
SHA-256 checksum against SHA256SUMS, and installs wind into --dir
(default: $HOME/.local/bin).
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
      shift 2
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

if [ -z "$INSTALL_DIR" ]; then
  [ -n "${HOME:-}" ] || fail "HOME is not set; pass --dir <directory>"
  INSTALL_DIR="${HOME}/.local/bin"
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
    x86_64|amd64) printf 'amd64\n' ;;
    *) fail "unsupported CPU architecture: $raw_arch (supported: arm64, amd64)" ;;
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
    v[0-9]*.[0-9]*.[0-9]*)
      # Confirm canonical vX.Y.Z without leading zeroes, matching release-ref.sh.
      rest="${1#v}"
      major="${rest%%.*}"
      tail="${rest#*.}"
      minor="${tail%%.*}"
      patch="${tail#*.}"
      case "$major:$minor:$patch" in
        *[!0-9:]*|*:*:*.|:*|*:*:|*::*) return 1 ;;
      esac
      for part in "$major" "$minor" "$patch"; do
        [ -n "$part" ] || return 1
        case "$part" in
          0) ;;
          0*) return 1 ;;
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

resolve_latest_version() {
  if [ -n "$DOWNLOAD_BASE" ] && [ -z "$LATEST_URL" ]; then
    if mirrored="$(resolve_latest_from_mirror "$DOWNLOAD_BASE")"; then
      printf '%s\n' "$mirrored"
      return 0
    fi
  fi
  if [ -n "$LATEST_URL" ]; then
    probe_url="$LATEST_URL"
  else
    validate_repo "$REPO"
    probe_url="https://github.com/${REPO}/releases/latest"
  fi
  effective_url="$(curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --max-time "$PROBE_MAX_TIME_SECS" -o /dev/null -w '%{url_effective}' "$probe_url")" || {
    if [ -n "$DOWNLOAD_BASE" ]; then
      fail "could not resolve latest release from ${DOWNLOAD_BASE%/}/latest or $probe_url; pass --version vX.Y.Z when using a mirror"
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

lookup_checksum() {
  sums_file="$1"
  target_name="$2"
  matched=""
  count=0
  cr="$(printf '\r')"
  while read -r digest filename extra || [ -n "${digest:-}" ]; do
    filename="${filename%"$cr"}"
    [ -n "$digest" ] || continue
    [ -z "$extra" ] || continue
    if [ "$filename" = "$target_name" ]; then
      matched="$digest"
      count=$((count + 1))
    fi
  done < "$sums_file"
  [ "$count" -eq 1 ] || fail "SHA256SUMS does not contain a unique entry for $target_name"
  case "$matched" in
    *[!0-9a-f]*) fail "invalid SHA-256 digest in SHA256SUMS for $target_name" ;;
  esac
  [ "${#matched}" -eq 64 ] || fail "invalid SHA-256 length in SHA256SUMS for $target_name"
  printf '%s\n' "$matched"
}

OS="$(detect_os)"
ARCH="$(detect_arch "$OS")"

if [ -z "$VERSION" ]; then
  VERSION="$(resolve_latest_version)"
else
  validate_version "$VERSION"
fi

if [ -z "$DOWNLOAD_BASE" ]; then
  validate_repo "$REPO"
  DOWNLOAD_BASE="https://github.com/${REPO}/releases/download"
fi
DOWNLOAD_BASE="${DOWNLOAD_BASE%/}"

ARCHIVE="windshare-${VERSION}-${OS}-${ARCH}.tar.gz"
ARCHIVE_URL="${DOWNLOAD_BASE}/${VERSION}/${ARCHIVE}"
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

printf 'Downloading %s...\n' "$ARCHIVE_URL" >&2
curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" "$ARCHIVE_URL" -o "$TMP_DIR/$ARCHIVE" || fail "failed to download $ARCHIVE_URL"
curl -fsSL --connect-timeout "$CONNECT_TIMEOUT_SECS" --max-time "$CHECKSUMS_MAX_TIME_SECS" "$CHECKSUMS_URL" -o "$TMP_DIR/SHA256SUMS" || fail "failed to download $CHECKSUMS_URL"

EXPECTED_SHA="$(lookup_checksum "$TMP_DIR/SHA256SUMS" "$ARCHIVE")"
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

mkdir -p -- "$INSTALL_DIR"
INSTALL_DIR="$(cd -- "$INSTALL_DIR" && pwd -P)"
STAGED_TARGET="${INSTALL_DIR}/.wind.tmp.$$"
install -m 0755 -- "$BINARY" "$STAGED_TARGET"
mv -f -- "$STAGED_TARGET" "$INSTALL_DIR/wind"
STAGED_TARGET=""

print_path_hint() {
  dir="$1"
  shell_path="${SHELL:-}"
  shell_name="${shell_path##*/}"
  case "$shell_name" in
    fish)
      printf 'Add %s to your PATH:\n  fish_add_path "%s"\n' "$dir" "$dir"
      return
      ;;
    zsh)
      profile_hint="~/.zshrc"
      ;;
    bash)
      profile_hint="~/.bashrc"
      ;;
    *)
      profile_hint=""
      ;;
  esac
  printf 'Add %s to your PATH:\n  export PATH="%s:$PATH"\n' "$dir" "$dir"
  if [ -n "$profile_hint" ]; then
    printf 'To persist across new shells:\n  echo '\''export PATH="%s:$PATH"'\'' >> %s\n' "$dir" "$profile_hint"
  fi
}

printf 'Installed %s/wind (%s, %s/%s).\n' "$INSTALL_DIR" "$VERSION" "$OS" "$ARCH"
case ":${PATH:-}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    print_path_hint "$INSTALL_DIR"
    ;;
esac
