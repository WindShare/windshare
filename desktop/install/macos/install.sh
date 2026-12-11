#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
source "$SCRIPT_DIR/install-meta.sh"

MODE="auto"
while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --user) MODE="user" ;;
    --system) MODE="system" ;;
    -h|--help)
      echo "Usage: $0 [--user | --system]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
  shift
done

if [[ "$MODE" == "auto" ]]; then
  if [[ "$(id -u)" -eq 0 ]]; then
    MODE="system"
  else
    MODE="user"
  fi
fi

if [[ "$MODE" == "system" ]]; then
  umask 022
fi

quote_shell() {
  local value="$1"
  printf "'%s'" "${value//\'/\'\\\'\'}"
}

write_persisted_meta() {
  local source_meta="$1"
  local target_meta="$2"
  local mode="$3"
  local line
  # Record the installation scope only in the persisted metadata copy (without
  # mutating the archive's install-meta.sh) so the persisted uninstaller stays
  # bound to this installation regardless of caller UID.
  rm -f -- "$target_meta"
  {
    while IFS= read -r line || [[ -n "$line" ]]; do
      case "$line" in
        INSTALL_MODE=*) continue ;;
      esac
      printf '%s\n' "$line"
    done < "$source_meta"
    printf 'INSTALL_MODE=%s\n' "$(quote_shell "$mode")"
  } > "$target_meta"
  chmod 0644 "$target_meta"
}

run_for_gui_user() {
  # Launch Services and Pasteboard/Services (pbs) are per-user Aqua session daemons.
  # Under `sudo ./install.sh --system`, execute refreshes inside `$SUDO_USER`'s session.
  if [[ "$MODE" == "system" ]]; then
    case "${SUDO_USER:-}" in
      ""|root|-*|*:*|*/*) ;;
      *)
        local target_uid
        target_uid="$(id -u "$SUDO_USER" 2>/dev/null || true)"
        if [[ "$target_uid" =~ ^[0-9]+$ ]] && command -v launchctl >/dev/null 2>&1; then
          if launchctl asuser "$target_uid" sudo -u "$SUDO_USER" -- "$@" >/dev/null 2>&1; then
            return 0
          fi
        fi
        if command -v sudo >/dev/null 2>&1; then
          sudo -u "$SUDO_USER" -- "$@" >/dev/null 2>&1 || true
          return 0
        fi
        ;;
    esac
  fi
  "$@" >/dev/null 2>&1 || true
}

SYSTEM_ROOT="${DESTDIR:-}"
SYSTEM_ROOT="${SYSTEM_ROOT%/}"
if [[ -z "$SYSTEM_ROOT" ]]; then
  # Guard real-host installs before touching /Applications or ~/Applications so
  # mismatched privilege levels fail fast instead of leaving partial or root-owned files.
  if [[ "$MODE" == "system" && "$(id -u)" -ne 0 ]]; then
    echo "System install requires root privileges. Run: sudo \"$0\" --system" >&2
    exit 1
  fi
  if [[ "$MODE" == "user" && "$(id -u)" -eq 0 ]]; then
    echo "User install must be run as your user account, not with sudo. Run: \"$0\" --user" >&2
    exit 1
  fi
fi
if [[ "$MODE" == "system" ]]; then
  APP_PARENT="/Applications"
  BIN_DIR="/usr/local/bin"
  SUPPORT_DIR="/Library/Application Support/windshare/${CHANNEL}"
else
  APP_PARENT="${HOME}/Applications"
  BIN_DIR="${HOME}/.local/bin"
  SUPPORT_DIR="${HOME}/Library/Application Support/windshare/${CHANNEL}"
fi

SOURCE_APP="${SCRIPT_DIR}/${APP_NAME}"
if [[ ! -d "$SOURCE_APP" ]]; then
  echo "Missing application bundle: ${SOURCE_APP}" >&2
  exit 1
fi

TARGET_APP_PARENT="${SYSTEM_ROOT}${APP_PARENT}"
TARGET_APP="${TARGET_APP_PARENT}/${APP_NAME}"
TARGET_BIN_DIR="${SYSTEM_ROOT}${BIN_DIR}"
TARGET_BIN="${TARGET_BIN_DIR}/${BIN_NAME}"
TARGET_SUPPORT_DIR="${SYSTEM_ROOT}${SUPPORT_DIR}"
APP_EXEC="${APP_PARENT}/${APP_NAME}/Contents/MacOS/windshare"
WRAPPER_MARKER="# windshare-macos-cli-wrapper"

mkdir -p "$TARGET_APP_PARENT" "$TARGET_BIN_DIR" "$TARGET_SUPPORT_DIR"
rm -rf -- "$TARGET_APP"
if command -v ditto >/dev/null 2>&1; then
  ditto "$SOURCE_APP" "$TARGET_APP"
else
  cp -R "$SOURCE_APP" "$TARGET_APP"
fi

# Install a thin POSIX wrapper instead of a bare symlink into Contents/MacOS so
# CLI launches resolve the canonical bundle executable and hand GUI ownership off
# to macOS Launch Services. Remove any existing path first so redirection cannot
# write through a prior symlink into the bundle binary.
rm -f -- "$TARGET_BIN"
{
  printf '%s\n' '#!/bin/sh'
  printf '%s\n' "$WRAPPER_MARKER"
  printf '%s\n' 'export WINDSHARE_MACOS_CLI_LAUNCH=1'
  printf 'exec %s "$@"\n' "$(quote_shell "$APP_EXEC")"
} > "$TARGET_BIN"
chmod 0755 "$TARGET_BIN"
write_persisted_meta "$SCRIPT_DIR/install-meta.sh" "${TARGET_SUPPORT_DIR}/install-meta.sh" "$MODE"
install -m 0755 "$SCRIPT_DIR/uninstall.sh" "${TARGET_SUPPORT_DIR}/uninstall.sh"

if [[ -z "$SYSTEM_ROOT" ]]; then
  LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
  if [[ -x "$LSREGISTER" ]]; then
    run_for_gui_user "$LSREGISTER" -f "$TARGET_APP"
  fi
  if [[ -x "/System/Library/CoreServices/pbs" ]]; then
    run_for_gui_user /System/Library/CoreServices/pbs -flush
  fi

  if [[ "$MODE" == "user" && -d "/Applications/${APP_NAME}" ]]; then
    echo "Warning: a system-wide ${APP_NAME} exists under /Applications and may compete with this user install." >&2
  elif [[ "$MODE" == "system" ]]; then
    case "${SUDO_USER:-}" in
      ""|root|-*|*:*|*/*) ;;
      *)
        USER_HOME="$(dscl . -read "/Users/${SUDO_USER}" NFSHomeDirectory 2>/dev/null | sed -n 's/^NFSHomeDirectory: //p' || true)"
        if [[ -n "$USER_HOME" && -d "${USER_HOME}/Applications/${APP_NAME}" ]]; then
          echo "Warning: a user ${APP_NAME} exists under ${USER_HOME}/Applications and may compete with this system install." >&2
        fi
        ;;
    esac
  fi

  if [[ "$MODE" == "user" && ":${PATH}:" != *":${BIN_DIR}:"* ]]; then
    echo "Note: CLI launcher installed at ${BIN_DIR}/${BIN_NAME}. Add ${BIN_DIR} to your PATH to run '${BIN_NAME}' from Terminal."
  fi
fi

echo "WindShare (${CHANNEL}) installed to ${TARGET_APP}."
echo "Finder integration:"
echo "  - Dock / open -a: Drag files or folders onto the WindShare Dock icon, or run: open -a \"${APP_NAME%.app}\" <paths>"
echo "  - Services menu & shortcut: Right-click files/folders -> Services -> Share with WindShare."
echo "  - In-app sharing: Drop files or folders into the WindShare window or pick them directly."
if [[ "$MODE" == "system" ]]; then
  echo "Remove with: sudo \"${SUPPORT_DIR}/uninstall.sh\" --system"
else
  echo "Remove with: \"${SUPPORT_DIR}/uninstall.sh\" --user"
fi
