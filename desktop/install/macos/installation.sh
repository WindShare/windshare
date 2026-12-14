#!/usr/bin/env bash
# Sourced by both archive scripts and the scope-bound uninstaller.

fail() {
  echo "WindShare: $*" >&2
  exit 1
}

exists() { [[ -e "$1" || -L "$1" ]]; }
regular() { [[ -f "$1" && ! -L "$1" ]]; }

read_identity() {
  local extra
  regular "$SCRIPT_DIR/install.meta" || return 1
  {
    IFS= read -r CHANNEL && IFS= read -r VERSION && IFS= read -r BUNDLE_ID &&
      IFS= read -r APP_NAME && IFS= read -r BIN_NAME && IFS= read -r INSTALL_MODE &&
      ! IFS= read -r extra
  } < "$SCRIPT_DIR/install.meta" || return 1
  [[ -z "$extra" && "$CHANNEL" =~ ^(development|release)$ && "$VERSION" =~ ^[0-9.]+$ &&
     "$BUNDLE_ID" =~ ^[a-zA-Z0-9.]+$ && "$APP_NAME" =~ ^[a-zA-Z0-9][a-zA-Z0-9\ ]*\.app$ &&
     "$BIN_NAME" =~ ^[a-zA-Z0-9][a-zA-Z0-9-]*$ && "$INSTALL_MODE" =~ ^(archive|user|system)$ ]]
}

set_system_root() {
  SYSTEM_ROOT="${DESTDIR:-}"
  [[ -z "$SYSTEM_ROOT" || "$SYSTEM_ROOT" == /* ]] || fail "Expected an absolute DESTDIR."
  while [[ "$SYSTEM_ROOT" == */ ]]; do SYSTEM_ROOT="${SYSTEM_ROOT%/}"; done
  # mkdir -p can make a missing component followed by .. resolve back to /
  # after the privilege check. Only the suffix after the last .. may be new.
  local path="$SYSTEM_ROOT/"
  if [[ "$path" == */../* && ! -d "${path%/../*}/.." ]]; then
    fail "Cannot resolve parent directories in DESTDIR: $SYSTEM_ROOT"
  fi
  if [[ "$SYSTEM_ROOT" -ef / ]]; then SYSTEM_ROOT=""; fi
}

# A command copied to a new terminal must retain the target even without the
# original environment. Only a live system installation calls for sudo.
installation_command() {
  local script="$1" scope="$2"
  if [[ -n "$SYSTEM_ROOT" ]]; then
    printf 'DESTDIR=%q ' "$SYSTEM_ROOT"
  elif [[ "$scope" == system ]]; then
    printf 'sudo '
  fi
  printf '%q --%s' "$script" "$scope"
}

select_installation() {
  local operation="$1" requested="" uid
  shift
  read_identity || fail "Invalid installation identity in $SCRIPT_DIR."
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --user|--system)
        [[ -z "$requested" || "$requested" == "${1#--}" ]] || fail "Choose either --user or --system."
        requested="${1#--}" ;;
      -h|--help) echo "Usage: $0 [--user | --system]"; exit 0 ;;
      *) fail "Unknown option: $1" ;;
    esac
    shift
  done
  uid="$(id -u)"
  AUTO=0
  if [[ "$INSTALL_MODE" != archive ]]; then
    if [[ -n "$requested" && "$requested" != "$INSTALL_MODE" ]]; then
      fail "Refusing --$requested: this uninstaller belongs to a $INSTALL_MODE installation ($SCRIPT_DIR)."
    fi
    MODE="$INSTALL_MODE"
  elif [[ -n "$requested" ]]; then
    MODE="$requested"
  else
    AUTO=1
    if [[ "$uid" -eq 0 ]]; then MODE=system; else MODE=user; fi
  fi

  set_system_root
  set_paths "$MODE" "${HOME:-}"
  trace "operation=$operation source=$INSTALL_MODE auto=$AUTO version=$VERSION"
  # A valid receipt proves ownership of the target, even if this script came
  # from a backup. Check the directory before suggesting a privileged retry.
  if [[ "$INSTALL_MODE" != archive && ! "$SCRIPT_DIR" -ef "$SUPPORT" ]]; then
    trace "operation=$operation action=refused reason=uninstaller_directory_mismatch"
    fail "This uninstaller belongs to $SCRIPT_DIR. Refusing to uninstall from $SUPPORT. Check HOME and DESTDIR."
  fi
  if [[ -z "$SYSTEM_ROOT" ]]; then
    if [[ "$MODE" == system && "$uid" -ne 0 ]]; then
      fail "System $operation requires root privileges. Run: $(installation_command "$SCRIPT_DIR/$operation.sh" "$MODE")"
    elif [[ "$MODE" == user && "$uid" -eq 0 ]]; then
      fail "User $operation must be run as your user account, not with sudo. Run: $(installation_command "$SCRIPT_DIR/$operation.sh" "$MODE")"
    fi
  fi
  if [[ "$MODE" == system ]]; then umask 022; fi
}

# A slash-only home would alias user applications and receipts with system ones.
valid_user_home() { [[ "$1" =~ ^/+[^/] ]]; }

# DESTDIR relocates filesystem operations, never the executable embedded in a launcher.
set_paths() {
  local prefix=""
  MODE="$1"
  if [[ "$MODE" == user ]]; then
    valid_user_home "$2" || fail "Expected an absolute user home."
    prefix="${2%/}"
    BIN_DIR="$prefix/.local/bin"
  else
    BIN_DIR=/usr/local/bin
  fi
  APP_PARENT="$prefix/Applications"
  SUPPORT_ROOT="$SYSTEM_ROOT$prefix/Library/Application Support/windshare"
  SUPPORT="$SUPPORT_ROOT/$CHANNEL"
  APP="$SYSTEM_ROOT$APP_PARENT/$APP_NAME"
  CLI="$SYSTEM_ROOT$BIN_DIR/$BIN_NAME"
  RECEIPT="$SUPPORT/receipt"
  JOURNAL="$SUPPORT/.upgrade"
}

# macOS ships shasum. GNU hosts also exercise the staged lifecycle in CI.
if command -v sha256sum >/dev/null 2>&1; then
  SHA256=(sha256sum)
else
  SHA256=(shasum -a 256)
fi

digest() { "${SHA256[@]}" | cut -d ' ' -f 1; }

# Compare the installed tree to its own receipt, never to the incoming version.
# Include new files and empty directories, but ignore timestamps and quarantine metadata.
bundle_digest() (
  [[ -d "$1" && ! -L "$1" ]] || return 1
  cd -P -- "$1" || return 1
  export LC_ALL=C
  local unsupported
  unsupported="$(find . ! -type f ! -type d -print)" || return 1
  [[ -z "$unsupported" ]] || return 1
  {
    find . -type d -print || return 1
    find . -type f -exec "${SHA256[@]}" {} +
  } | sort | digest
)

SUPPORT_FILES=(install.meta installation.sh uninstall.sh)
support_digest() (
  cd -P -- "$1" || return 1
  local file
  for file in "${SUPPORT_FILES[@]}"; do regular "$file" || return 1; done
  "${SHA256[@]}" "${SUPPORT_FILES[@]}" | digest
)

# A receipt contains evidence only. Never source it or take a destination path from it.
read_receipt() {
  local bundle scope extra
  local hash='^[a-f0-9]{64}$'
  [[ ! -L "$SUPPORT_ROOT" && ! -L "$SUPPORT" ]] && regular "$RECEIPT" || return 1
  {
    IFS=' ' read -r bundle scope APP_HASH CLI_HASH SUPPORT_HASH extra &&
      [[ -z "$extra" ]] && ! IFS= read -r extra
  } < "$RECEIPT" || return 1
  [[ -z "$extra" && "$bundle" == "$BUNDLE_ID" && "$scope" == "$MODE" && "$APP_HASH" =~ $hash &&
     ( "$CLI_HASH" == skipped || "$CLI_HASH" =~ $hash ) && "$SUPPORT_HASH" =~ $hash ]]
}

inspect_installation() {
  local actual file
  RECORD=missing
  APP_STATE=missing
  CLI_STATE=missing
  if exists "$APP"; then APP_STATE=unmanaged; fi
  if exists "$CLI"; then CLI_STATE=unmanaged; fi
  if [[ -L "$SUPPORT_ROOT" || -L "$SUPPORT" ]]; then
    RECORD=unknown
  elif read_receipt; then
    RECORD=unknown
    if actual="$(support_digest "$SUPPORT")" && [[ "$actual" == "$SUPPORT_HASH" ]]; then
      RECORD=managed
    fi
    if [[ "$APP_STATE" != missing ]] && actual="$(bundle_digest "$APP")" && [[ "$actual" == "$APP_HASH" ]]; then
      APP_STATE=managed
    fi
    if [[ "$CLI_HASH" != skipped ]] && regular "$CLI" &&
        actual="$(digest < "$CLI")" && [[ "$actual" == "$CLI_HASH" ]]; then
      CLI_STATE=managed
    fi
  else
    for file in "${SUPPORT_FILES[@]}" receipt; do
      if exists "$SUPPORT/$file"; then RECORD=unknown; fi
    done
  fi
  trace "record=$RECORD app=$APP_STATE launcher=$CLI_STATE"
}

lock_installation() {
  # The directory stays in place across all component renames. The shell and
  # its children share this open description, even if the shell dies during mv.
  command -v perl >/dev/null || fail "Perl is required for the installation lock."
  exec 9<"$SUPPORT"
  perl -MFcntl=:flock -e 'flock(STDIN, LOCK_EX | LOCK_NB) or die "$!\n"' <&9 ||
    fail "Cannot lock $SUPPORT. Check for another installer and retry."
  if exists "$SUPPORT/.lock"; then
    fail "Earlier installer lock at $SUPPORT/.lock. Check for an active installation and preserve any backups before moving the old lock aside."
  fi
}

unlock_installation() {
  exec 9<&-
}

trace() {
  if [[ "${WINDSHARE_TRACE:-}" == 1 ]]; then
    echo "event=macos.installation pid=$$ channel=$CHANNEL scope=$MODE $*" >&2
  fi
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

# An uncertain peer must never cause loss of a shared activation. A stray
# command or an empty support directory alone does not identify an installation.
other_installation() (
  local home
  if [[ "$MODE" == user ]]; then
    set_paths system ""
  else
    home="$(resolve_user_home)"
    if ! valid_user_home "$home"; then
      trace "action=skip_peer_check reason=invalid_user_home"
      return 0
    fi
    set_paths user "$home"
  fi
  if exists "$APP" || exists "$RECEIPT"; then printf '%s\n' "$APP"; fi
)

LSREGISTER=/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister
PBS=/System/Library/CoreServices/pbs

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
