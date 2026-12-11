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

SYSTEM_ROOT="${DESTDIR:-}"
SYSTEM_ROOT="${SYSTEM_ROOT%/}"
if [[ "$MODE" == "system" ]]; then
  APP_PARENT="/Applications"
  BIN_DIR="/usr/local/bin"
else
  APP_PARENT="${HOME}/Applications"
  BIN_DIR="${HOME}/.local/bin"
fi

SOURCE_APP="${SCRIPT_DIR}/${APP_NAME}"
if [[ ! -d "$SOURCE_APP" ]]; then
  echo "Missing application bundle: ${SOURCE_APP}" >&2
  exit 1
fi

TARGET_APP_PARENT="${SYSTEM_ROOT}${APP_PARENT}"
TARGET_APP="${TARGET_APP_PARENT}/${APP_NAME}"
TARGET_BIN_DIR="${SYSTEM_ROOT}${BIN_DIR}"
APP_EXEC="${APP_PARENT}/${APP_NAME}/Contents/MacOS/windshare"
APPEX_PATH="${TARGET_APP}/Contents/PlugIns/${SHARE_EXTENSION_BUNDLE_NAME}"

mkdir -p "$TARGET_APP_PARENT" "$TARGET_BIN_DIR"
rm -rf -- "$TARGET_APP"
if command -v ditto >/dev/null 2>&1; then
  ditto "$SOURCE_APP" "$TARGET_APP"
else
  cp -R "$SOURCE_APP" "$TARGET_APP"
fi

ln -sfn "$APP_EXEC" "${TARGET_BIN_DIR}/${BIN_NAME}"

if [[ -z "$SYSTEM_ROOT" ]]; then
  LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
  if [[ -x "$LSREGISTER" ]]; then
    "$LSREGISTER" -f "$TARGET_APP" >/dev/null 2>&1 || true
  fi
  if command -v pluginkit >/dev/null 2>&1 && [[ -d "$APPEX_PATH" ]]; then
    pluginkit -a "$APPEX_PATH" >/dev/null 2>&1 || true
  fi
  if [[ -x "/System/Library/CoreServices/pbs" ]]; then
    /System/Library/CoreServices/pbs -flush >/dev/null 2>&1 || true
  fi

  if [[ "$MODE" == "user" && -d "/Applications/${APP_NAME}" ]]; then
    echo "Warning: a system-wide ${APP_NAME} exists under /Applications and may compete with this user install." >&2
  elif [[ "$MODE" == "system" ]]; then
    case "${SUDO_USER:-}" in
      ""|root|-*|*:*|*/*) ;;
      *)
        USER_HOME="$(dscl . -read "/Users/${SUDO_USER}" NFSHomeDirectory 2>/dev/null | awk '{print $2}' || true)"
        if [[ -n "$USER_HOME" && -d "${USER_HOME}/Applications/${APP_NAME}" ]]; then
          echo "Warning: a user ${APP_NAME} exists under ${USER_HOME}/Applications and may compete with this system install." >&2
        fi
        ;;
    esac
  fi
fi

echo "WindShare (${CHANNEL}) installed to ${TARGET_APP}."
echo "Finder integration:"
echo "  - Share menu: Right-click files/folders -> Share -> WindShare (enable under System Settings -> Login Items & Extensions -> Sharing if not already active)."
echo "  - Services menu & shortcut: Right-click files/folders -> Services -> Share with WindShare."
echo "  - Dock / Open With: Drag files or folders onto the WindShare Dock icon."
echo "Remove with: ${SCRIPT_DIR}/uninstall.sh --${MODE}"
