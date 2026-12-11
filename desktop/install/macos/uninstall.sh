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

SYSTEM_ROOT="${DESTDIR:-}"
SYSTEM_ROOT="${SYSTEM_ROOT%/}"
if [[ "$MODE" == "system" ]]; then
  APP_PARENT="/Applications"
  BIN_DIR="/usr/local/bin"
else
  APP_PARENT="${HOME}/Applications"
  BIN_DIR="${HOME}/.local/bin"
fi

TARGET_APP="${SYSTEM_ROOT}${APP_PARENT}/${APP_NAME}"
TARGET_BIN="${SYSTEM_ROOT}${BIN_DIR}/${BIN_NAME}"
EXPECTED_EXEC="${APP_PARENT}/${APP_NAME}/Contents/MacOS/windshare"
APPEX_PATH="${TARGET_APP}/Contents/PlugIns/${SHARE_EXTENSION_BUNDLE_NAME}"

if [[ -z "$SYSTEM_ROOT" ]] && command -v pluginkit >/dev/null 2>&1 && [[ -d "$APPEX_PATH" ]]; then
  pluginkit -r "$APPEX_PATH" >/dev/null 2>&1 || true
fi

if [[ -L "$TARGET_BIN" ]]; then
  LINK_TARGET="$(readlink "$TARGET_BIN" || true)"
  if [[ "$LINK_TARGET" == "$EXPECTED_EXEC" ]]; then
    rm -f -- "$TARGET_BIN"
  fi
fi

rm -rf -- "$TARGET_APP"

if [[ -z "$SYSTEM_ROOT" ]] && [[ -x "/System/Library/CoreServices/pbs" ]]; then
  /System/Library/CoreServices/pbs -flush >/dev/null 2>&1 || true
fi

echo "Removed WindShare (${CHANNEL}) from ${TARGET_APP}."
