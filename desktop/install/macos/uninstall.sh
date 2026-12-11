#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Prevent ambient environment variables from masquerading as persisted install metadata.
INSTALL_MODE=""
# shellcheck source=/dev/null
source "$SCRIPT_DIR/install-meta.sh"

REQUESTED_MODE=""
while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --user) REQUESTED_MODE="user" ;;
    --system) REQUESTED_MODE="system" ;;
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

PERSISTED_MODE="${INSTALL_MODE:-}"
case "$PERSISTED_MODE" in
  ""|user|system) ;;
  *)
    echo "Invalid INSTALL_MODE in ${SCRIPT_DIR}/install-meta.sh: ${PERSISTED_MODE}" >&2
    exit 1
    ;;
esac

if [[ -n "$PERSISTED_MODE" ]]; then
  # Persisted uninstallers belong to one concrete installation; refuse conflicting
  # flags instead of targeting a different scope.
  if [[ -n "$REQUESTED_MODE" && "$REQUESTED_MODE" != "$PERSISTED_MODE" ]]; then
    echo "Refusing --${REQUESTED_MODE}: this uninstaller belongs to a ${PERSISTED_MODE} installation (${SCRIPT_DIR})." >&2
    exit 1
  fi
  MODE="$PERSISTED_MODE"
  MODE_SOURCE="persisted"
elif [[ -n "$REQUESTED_MODE" ]]; then
  MODE="$REQUESTED_MODE"
  MODE_SOURCE="flag"
else
  if [[ "$(id -u)" -eq 0 ]]; then
    MODE="system"
  else
    MODE="user"
  fi
  MODE_SOURCE="auto"
fi

SYSTEM_ROOT="${DESTDIR:-}"
SYSTEM_ROOT="${SYSTEM_ROOT%/}"
if [[ -z "$SYSTEM_ROOT" ]]; then
  # Enforce privilege alignment before mutating Launch Services, CLI wrappers,
  # or user state; staged DESTDIR runs intentionally execute without root.
  if [[ "$MODE" == "system" && "$(id -u)" -ne 0 ]]; then
    echo "System uninstall requires root privileges. Run: sudo \"$0\" --system" >&2
    exit 1
  fi
  if [[ "$MODE" == "user" && "$(id -u)" -eq 0 ]]; then
    echo "User uninstall must be run as your user account, not with sudo. Run: \"$0\" --user" >&2
    exit 1
  fi
fi

quote_shell() {
  local value="$1"
  printf "'%s'" "${value//\'/\'\\\'\'}"
}

WRAPPER_MARKER="# windshare-macos-cli-wrapper"

is_managed_cli_wrapper() {
  local path="$1"
  local expected_exec="$2"
  local expected_line
  expected_line="exec $(quote_shell "$expected_exec") \"\$@\""
  [[ -f "$path" && ! -L "$path" ]] \
    && grep -Fqx "$WRAPPER_MARKER" "$path" 2>/dev/null \
    && grep -Fqx "$expected_line" "$path" 2>/dev/null
}

resolve_user_home() {
  if [[ "$MODE" == "system" ]]; then
    case "${SUDO_USER:-}" in
      ""|root|-*|*:*|*/*) ;;
      *)
        if command -v dscl >/dev/null 2>&1; then
          local sudo_home
          sudo_home="$(dscl . -read "/Users/${SUDO_USER}" NFSHomeDirectory 2>/dev/null | sed -n 's/^NFSHomeDirectory: //p' || true)"
          if [[ -n "$sudo_home" ]]; then
            printf '%s\n' "$sudo_home"
            return 0
          fi
        fi
        ;;
    esac
  fi
  printf '%s\n' "${HOME:-}"
}

has_core_install_artifacts() {
  local mode="$1"
  local user_home="${2:-${HOME:-}}"
  local app_parent bin_dir support_dir
  if [[ "$mode" == "system" ]]; then
    app_parent="/Applications"
    bin_dir="/usr/local/bin"
    support_dir="/Library/Application Support/windshare/${CHANNEL}"
  else
    if [[ -z "$user_home" ]]; then
      return 1
    fi
    app_parent="${user_home}/Applications"
    bin_dir="${user_home}/.local/bin"
    support_dir="${user_home}/Library/Application Support/windshare/${CHANNEL}"
  fi
  local app_path="${SYSTEM_ROOT}${app_parent}/${APP_NAME}"
  local bin_path="${SYSTEM_ROOT}${bin_dir}/${BIN_NAME}"
  local support_path="${SYSTEM_ROOT}${support_dir}"
  local expected_exec="${app_parent}/${APP_NAME}/Contents/MacOS/windshare"

  [[ -e "$app_path" || -L "$app_path" ]] \
    || [[ -e "${support_path}/install-meta.sh" || -e "${support_path}/uninstall.sh" || -d "$support_path" ]] \
    || is_managed_cli_wrapper "$bin_path" "$expected_exec"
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
SUPERSHARE_DIR=""
SUPERSHARE_FILE=""
if [[ "$MODE" == "user" ]]; then
  SUPERSHARE_DIR="${SYSTEM_ROOT}${HOME}/Library/Application Support/windshare/desktop/${CHANNEL}"
  SUPERSHARE_FILE="${SUPERSHARE_DIR}/supershare"
fi

HAS_CORE_ARTIFACTS=0
if has_core_install_artifacts "$MODE" "${HOME:-}"; then
  HAS_CORE_ARTIFACTS=1
fi
HAS_SUPERSHARE=0
if [[ "$MODE" == "user" && ( -e "$SUPERSHARE_FILE" || -L "$SUPERSHARE_FILE" ) ]]; then
  HAS_SUPERSHARE=1
fi

if [[ "$HAS_CORE_ARTIFACTS" -eq 0 ]]; then
  # When running an unbound archive uninstaller without an explicit mode flag,
  # refuse to wipe per-user SuperShare state or claim success if only the other
  # scope is installed.
  if [[ "$MODE_SOURCE" == "auto" ]]; then
    if [[ "$MODE" == "user" ]] && has_core_install_artifacts "system"; then
      echo "No user installation of WindShare (${CHANNEL}) found, but a system installation exists at ${SYSTEM_ROOT}/Applications/${APP_NAME}. Run: sudo \"$0\" --system" >&2
      exit 1
    fi
    if [[ "$MODE" == "system" ]]; then
      DETECTED_USER_HOME="$(resolve_user_home)"
      if [[ -n "$DETECTED_USER_HOME" ]] && has_core_install_artifacts "user" "$DETECTED_USER_HOME"; then
        echo "No system installation of WindShare (${CHANNEL}) found, but a user installation exists at ${SYSTEM_ROOT}${DETECTED_USER_HOME}/Applications/${APP_NAME}. Run without sudo: \"$0\" --user" >&2
        exit 1
      fi
    fi
  fi

  if [[ "$HAS_SUPERSHARE" -eq 0 ]]; then
    echo "WindShare (${CHANNEL}) is not installed at ${TARGET_APP} (nothing to remove)."
    if [[ "$MODE" == "user" ]] && has_core_install_artifacts "system"; then
      echo "Note: a system installation exists at ${SYSTEM_ROOT}/Applications/${APP_NAME}. Remove it with: sudo \"$0\" --system" >&2
    elif [[ "$MODE" == "system" ]]; then
      DETECTED_USER_HOME="$(resolve_user_home)"
      if [[ -n "$DETECTED_USER_HOME" ]] && has_core_install_artifacts "user" "$DETECTED_USER_HOME"; then
        echo "Note: a user installation exists at ${SYSTEM_ROOT}${DETECTED_USER_HOME}/Applications/${APP_NAME}. Remove it without sudo: \"$0\" --user" >&2
      fi
    fi
    exit 0
  fi
fi

if [[ -z "$SYSTEM_ROOT" ]]; then
  LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
  if [[ -x "$LSREGISTER" && -d "$TARGET_APP" ]]; then
    run_for_gui_user "$LSREGISTER" -u "$TARGET_APP"
  fi
fi

if is_managed_cli_wrapper "$TARGET_BIN" "$EXPECTED_EXEC"; then
  rm -f -- "$TARGET_BIN"
fi

rm -rf -- "$TARGET_APP"
rm -f -- "${TARGET_SUPPORT_DIR}/install-meta.sh" "${TARGET_SUPPORT_DIR}/uninstall.sh"
rmdir "${TARGET_SUPPORT_DIR}" 2>/dev/null || true
if [[ "$MODE" == "user" ]]; then
  # Reset channel-scoped SuperShare state on user uninstall (matching Windows and Linux)
  # while preserving roaming sharing settings.
  rm -f -- "$SUPERSHARE_FILE"
  rmdir "${SUPERSHARE_DIR}" 2>/dev/null || true
  rmdir "$(dirname "${SUPERSHARE_DIR}")" 2>/dev/null || true
fi
rmdir "$(dirname "${TARGET_SUPPORT_DIR}")" 2>/dev/null || true

if [[ -z "$SYSTEM_ROOT" && -x "/System/Library/CoreServices/pbs" ]]; then
  run_for_gui_user /System/Library/CoreServices/pbs -flush
fi

echo "Removed WindShare (${CHANNEL}) from ${TARGET_APP}."
