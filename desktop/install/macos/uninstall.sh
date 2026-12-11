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

quote_shell() {
  local value="$1"
  printf "'%s'" "${value//\'/\'\\\'\'}"
}

run_for_gui_user() {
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
if [[ "$MODE" == "system" ]]; then
  APP_PARENT="/Applications"
  BIN_DIR="/usr/local/bin"
  SUPPORT_DIR="/Library/Application Support/windshare/${CHANNEL}"
else
  APP_PARENT="${HOME}/Applications"
  BIN_DIR="${HOME}/.local/bin"
  SUPPORT_DIR="${HOME}/Library/Application Support/windshare/${CHANNEL}"
fi

TARGET_APP="${SYSTEM_ROOT}${APP_PARENT}/${APP_NAME}"
TARGET_BIN="${SYSTEM_ROOT}${BIN_DIR}/${BIN_NAME}"
TARGET_SUPPORT_DIR="${SYSTEM_ROOT}${SUPPORT_DIR}"
EXPECTED_EXEC="${APP_PARENT}/${APP_NAME}/Contents/MacOS/windshare"
WRAPPER_MARKER="# windshare-macos-cli-wrapper"
EXPECTED_EXEC_LINE="exec $(quote_shell "$EXPECTED_EXEC") \"\$@\""

if [[ -z "$SYSTEM_ROOT" ]]; then
  LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
  if [[ -x "$LSREGISTER" && -d "$TARGET_APP" ]]; then
    run_for_gui_user "$LSREGISTER" -u "$TARGET_APP"
  fi
fi

if [[ -f "$TARGET_BIN" && ! -L "$TARGET_BIN" ]] \
  && grep -Fqx "$WRAPPER_MARKER" "$TARGET_BIN" \
  && grep -Fqx "$EXPECTED_EXEC_LINE" "$TARGET_BIN"; then
  rm -f -- "$TARGET_BIN"
fi

rm -rf -- "$TARGET_APP"
rm -f -- "${TARGET_SUPPORT_DIR}/install-meta.sh" "${TARGET_SUPPORT_DIR}/uninstall.sh"
rmdir "${TARGET_SUPPORT_DIR}" 2>/dev/null || true
if [[ "$MODE" == "user" ]]; then
  # Reset channel-scoped SuperShare state on user uninstall (matching Windows and Linux)
  # while preserving roaming sharing settings.
  SUPERSHARE_DIR="${SYSTEM_ROOT}${HOME}/Library/Application Support/windshare/desktop/${CHANNEL}"
  rm -f -- "${SUPERSHARE_DIR}/supershare"
  rmdir "${SUPERSHARE_DIR}" 2>/dev/null || true
  rmdir "$(dirname "${SUPERSHARE_DIR}")" 2>/dev/null || true
fi
rmdir "$(dirname "${TARGET_SUPPORT_DIR}")" 2>/dev/null || true

if [[ -z "$SYSTEM_ROOT" && -x "/System/Library/CoreServices/pbs" ]]; then
  run_for_gui_user /System/Library/CoreServices/pbs -flush
fi

echo "Removed WindShare (${CHANNEL}) from ${TARGET_APP}."
