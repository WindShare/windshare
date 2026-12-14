#!/usr/bin/env bash
# Both archive entry points derive their targets here. Never load metadata from
# the installation being inspected when running a freshly extracted archive.
INSTALL_SCOPE=archive
# shellcheck source=/dev/null
source "$SCRIPT_DIR/install-meta.sh"

fail() { echo "WindShare: $*" >&2; exit 1; }
exists() { [[ -e "$1" || -L "$1" ]]; }
regular() { [[ -f "$1" && ! -L "$1" ]]; }
trace() {
  if [[ "${WINDSHARE_INSTALL_TRACE:-0}" == 1 ]]; then
    printf 'windshare.install pid=%s channel=%s scope=%s %s\n' "$$" "$CHANNEL" "$MODE" "$*" >&2
  fi
}

# Receipts and launcher targets compare path text. Keep symlinks and literal
# directory names intact, including newlines that command substitution would drop.
trim_trailing_slashes() {
  local -n directory="$1"
  while [[ "$directory" == */ && "$directory" != / ]]; do
    directory="${directory%/}"
  done
}

select_installation() {
  OPERATION="$1"
  shift
  MODE=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --user|--system)
        [[ -z "$MODE" || "$MODE" == "${1#--}" ]] || fail "Choose either --user or --system."
        MODE="${1#--}" ;;
      -h|--help) echo "Usage: $0 [--user | --system]"; exit 0 ;;
      *) fail "Unknown option: $1" ;;
    esac
    shift
  done
  if [[ "$INSTALL_SCOPE" != archive ]]; then
    [[ -z "$MODE" || "$MODE" == "$INSTALL_SCOPE" ]] || fail "This uninstaller belongs to the $INSTALL_SCOPE installation."
    MODE="$INSTALL_SCOPE"
  elif [[ -z "$MODE" ]]; then
    if [[ "$EUID" == 0 ]]; then MODE=system; else MODE=user; fi
  fi

  SYSTEM_ROOT=""
  if [[ "$MODE" == system ]]; then
    umask 022
    SYSTEM_ROOT="${DESTDIR:-}"
    SYSTEM_ROOT="${SYSTEM_ROOT%/}"
    [[ -z "$SYSTEM_ROOT" || "$SYSTEM_ROOT" == /* ]] || fail "Expected an absolute DESTDIR."
    if [[ "$SYSTEM_ROOT" -ef / ]]; then SYSTEM_ROOT=""; fi
    APP_DIR="/usr/lib/$INSTALL_SUBDIR"
    BIN_DIR=/usr/bin
    SHARE_DIR=/usr/share
    RECEIPT="$SYSTEM_ROOT$APP_DIR/.archive-receipt"
  else
    local home="${HOME:-}" config_dir
    trim_trailing_slashes home
    [[ "$home" == /* && "$home" != / ]] || fail "Expected an absolute user home."
    APP_DIR="$home/.local/lib/windshare/$CHANNEL"
    BIN_DIR="$home/.local/bin"
    SHARE_DIR="${XDG_DATA_HOME:-$home/.local/share}"
    config_dir="${XDG_CONFIG_HOME:-$home/.config}"
    trim_trailing_slashes SHARE_DIR
    trim_trailing_slashes config_dir
    [[ "$SHARE_DIR" == /* && "$config_dir" == /* ]] || fail "Expected absolute XDG paths."
    THUNAR_UCA="$config_dir/Thunar/uca.xml"
    # Keep evidence for menu cleanup even if the user has already deleted the app.
    RECEIPT="$APP_DIR.receipt"
    [[ ! -L "${APP_DIR%/*}" ]] || fail "Refusing redirected installation at ${APP_DIR%/*}."
  fi
  TARGET_APP_DIR="$SYSTEM_ROOT$APP_DIR"
  [[ ! -L "$TARGET_APP_DIR" ]] || fail "Refusing redirected installation at $TARGET_APP_DIR."
  if [[ "$INSTALL_SCOPE" != archive && ! "$SCRIPT_DIR" -ef "$TARGET_APP_DIR" ]]; then
    fail "This uninstaller belongs to $SCRIPT_DIR, not $TARGET_APP_DIR."
  fi
  trace "operation=$OPERATION source=$INSTALL_SCOPE"
}

live_system() { [[ "$MODE" == system && -z "$SYSTEM_ROOT" ]]; }

# A staged uninstall must target the same tree, even if the host also has WindShare.
archive_command() {
  if live_system; then
    printf 'sudo '
  elif [[ -n "$SYSTEM_ROOT" ]]; then
    printf 'DESTDIR=%q ' "$SYSTEM_ROOT"
  fi
  printf '%q --%s' "$1" "$MODE"
}

detect_nautilus_ext_dir() {
  local candidate
  if command -v pkg-config >/dev/null 2>&1; then
    local pc_dir
    pc_dir="$(pkg-config --variable=extensiondir libnautilus-extension-4 2>/dev/null || true)"
    if [[ -n "$pc_dir" ]]; then
      printf '%s\n' "$pc_dir"
      return
    fi
  fi
  for candidate in \
    "/usr/lib/${MULTIARCH}/nautilus/extensions-4" \
    "/usr/lib64/nautilus/extensions-4" \
    "/usr/lib/nautilus/extensions-4"; do
    if [[ -d "$SYSTEM_ROOT$candidate" ]]; then
      printf '%s\n' "$candidate"
      return
    fi
  done
  printf '/usr/lib/%s/nautilus/extensions-4\n' "$MULTIARCH"
}

# Logical paths keep staged installs relocatable. The receipt contributes
# fingerprints only. A verified directory list can locate a fixed link name.
declare -A FILE_SOURCE=() FILE_MODE=() LINK_TARGET=()
declare -a RETIRING_EXT_DIRS=()

validate_extension_dir() {
  # Each directory occupies one line. Reject path aliases before comparing
  # planned and previously published links or applying the staging prefix.
  [[ "$1" == /* && "$1" != */ && "$1" != *//* && "$1/" != */../* &&
     "$1/" != */./* && "$1" != *[[:cntrl:]]* ]] ||
    fail "Invalid Nautilus extension directory."
}

archive_file() {
  FILE_SOURCE["$1"]="$2"
  FILE_MODE["$1"]="$3"
}

plan_archive() {
  local name size menu_mode=0644 generated="$1"
  for name in windshare libwindshare_host.so libwindshare_shell.so uninstall.sh thunar-uca.py; do
    archive_file "$APP_DIR/$name" "$SCRIPT_DIR/$name" 0755
  done
  for name in "${LICENSE_FILES[@]}" README.txt installation.sh; do
    archive_file "$APP_DIR/$name" "$SCRIPT_DIR/$name" 0644
  done
  archive_file "$APP_DIR/install-meta.sh" "$generated/install-meta.sh" 0644
  LINK_TARGET["$BIN_DIR/$BIN_NAME"]="$APP_DIR/windshare"

  for size in "${ICON_SIZES[@]}"; do
    name="icons/hicolor/$size/apps/$APP_ID.png"
    archive_file "$SHARE_DIR/$name" "$SCRIPT_DIR/$name" 0644
  done
  name="icons/hicolor/scalable/apps/$APP_ID.svg"
  archive_file "$SHARE_DIR/$name" "$SCRIPT_DIR/$name" 0644

  # KDE requires executable user-owned menus, even on a clean Plasma 5 account.
  if [[ "$MODE" == user ]]; then menu_mode=0755; fi
  archive_file "$SHARE_DIR/applications/$APP_ID.desktop" "$generated/app" 0644
  archive_file "$SHARE_DIR/kio/servicemenus/$SERVICE_MENU_NAME" "$generated/kf6" "$menu_mode"
  archive_file "$SHARE_DIR/kservices5/ServiceMenus/$SERVICE_MENU_NAME" "$generated/kf5" "$menu_mode"
  archive_file "$SHARE_DIR/nemo/actions/$NEMO_ACTION_NAME" "$generated/nemo" 0644

  if [[ "$MODE" == user || "$OPERATION" == install ]]; then
    NAUTILUS_EXT_DIR="$(detect_nautilus_ext_dir)"
    [[ "$NAUTILUS_EXT_DIR" == /* && "$NAUTILUS_EXT_DIR/" != */../* ]] || fail "Expected an absolute Nautilus extension directory."
  fi
  if [[ "$MODE" == system ]]; then
    NAUTILUS_RECORD="$APP_DIR/.nautilus-dirs"
    NAUTILUS_TARGET="$APP_DIR/libwindshare_shell.so"
    archive_file "$NAUTILUS_RECORD" "$generated/nautilus-dirs" 0644
    if [[ "$OPERATION" == install ]]; then
      # Pin distribution aliases like lib64 on a live host. A staging tree
      # must never resolve its logical paths against the host's symlinks.
      if live_system; then NAUTILUS_EXT_DIR="$(readlink -m -- "$NAUTILUS_EXT_DIR")"; fi
      trim_trailing_slashes NAUTILUS_EXT_DIR
      validate_extension_dir "$NAUTILUS_EXT_DIR"
      LINK_TARGET["$NAUTILUS_EXT_DIR/$NAUTILUS_LIB_NAME"]="$NAUTILUS_TARGET"
    fi
  else
    NAUTILUS_SCRIPT="$SHARE_DIR/nautilus/scripts/$SCRIPT_NAME"
    archive_file "$NAUTILUS_SCRIPT" "$generated/nautilus" 0755
  fi
}

# Respect the configured XDG root, but don't follow redirects within it.
# A staging tree must never route operations back to the host filesystem.
check_parents() {
  local path parent
  for path in "$@"; do
    parent="${path%/*}"
    while [[ -n "$parent" ]]; do
      if [[ -z "$SYSTEM_ROOT" && "$path" != */"$NAUTILUS_LIB_NAME" ]]; then
        [[ "$parent" != "$SHARE_DIR" && "$parent" != "$BIN_DIR" ]] || break
        [[ "$parent" == "$APP_DIR" || "$parent" == "$APP_DIR/"* || "$parent" == "$SHARE_DIR/"* ]] || break
      fi
      if [[ -L "$SYSTEM_ROOT$parent" || ( -e "$SYSTEM_ROOT$parent" && ! -d "$SYSTEM_ROOT$parent" ) ]]; then
        fail "Refusing redirected or invalid directory at $SYSTEM_ROOT$parent."
      fi
      parent="${parent%/*}"
    done
  done
}

check_package_ownership() {
  [[ "$MODE" == system ]] || return 0
  local db="$SYSTEM_ROOT/var/lib/dpkg" owners status=0
  [[ -d "$db" ]] || return 0
  command -v dpkg-query >/dev/null || fail "Cannot check system package ownership in $db without dpkg-query."
  # A mixed query returns 1 even when some paths have owners. Stale archive
  # metadata may survive a .deb overlay, so package ownership always wins.
  owners="$(dpkg-query --admindir="$db" -S "$@" 2>/dev/null)" || status=$?
  if [[ -n "$owners" ]]; then
    trace "decision=refuse reason=package_owned"
    fail "Use the package manager for this installation. Package-owned path: ${owners%%$'\n'*}"
  fi
  (( status <= 1 )) || fail "Could not check package ownership in $db."
}

check_paths() {
  check_parents "$@"
  check_package_ownership "$@"
}

# Re-extracted installers can recover custom pkg-config locations without
# sourcing installed code. Only a file covered by this transaction is evidence.
load_extension_dirs() {
  [[ "$MODE" == system ]] || return 0
  matches_file "$NAUTILUS_RECORD" || return 0
  local dir path
  local -a previous=()
  while IFS= read -r dir; do
    validate_extension_dir "$dir"
    path="$dir/$NAUTILUS_LIB_NAME"
    if [[ "$OPERATION" == uninstall ]]; then
      LINK_TARGET["$path"]="$NAUTILUS_TARGET"
    elif [[ "$dir" == "$NAUTILUS_EXT_DIR" || "$SYSTEM_ROOT$dir" -ef "$SYSTEM_ROOT$NAUTILUS_EXT_DIR" ]]; then
      # A bind mount can make two distinct names refer to the same live link.
      continue
    else
      RETIRING_EXT_DIRS+=("$dir")
    fi
    previous+=("$path")
  done < "$SYSTEM_ROOT$NAUTILUS_RECORD"
  if (( ${#previous[@]} )); then
    check_paths "${previous[@]}"
    trace "action=restore_extensions count=${#previous[@]}"
  fi
}

# Serializing on a directory keeps the lock stable across receipt renames, and
# prevents recovery from collecting a live writer's staging file.
lock_archive() {
  local dir="${RECEIPT%/*}"
  if [[ "$OPERATION" == install ]]; then mkdir -p -- "$dir"; fi
  [[ -d "$dir" ]] || return 0
  exec {ARCHIVE_LOCK}<"$dir"
  flock -n "$ARCHIVE_LOCK" || fail "Cannot lock $dir. Retry after any installation or removal finishes."
}

readonly TOKEN_TEMPLATE=XXXXXXXXXXXX

stage_path() {
  printf '%s/.%s.install.%s\n' "${1%/*}" "$APP_ID" "$TRANSACTION"
}

# Only one sibling can be in flight. Reconstruct its possible locations from
# the checked inventory, never from path data supplied by an interrupted run.
discard_stage() {
  local path stage
  for path in "${!FILE_SOURCE[@]}" "${RECEIPT#"$SYSTEM_ROOT"}"; do
    stage="$(stage_path "$SYSTEM_ROOT$path")"
    if regular "$stage"; then
      rm -- "$stage"
      trace "action=discard_stage transaction=$TRANSACTION"
    fi
  done
}

inspect_archive() {
  local header
  check_paths "${!FILE_SOURCE[@]}" "${!LINK_TARGET[@]}"
  if live_system && (( EUID != 0 )); then
    trace "operation=$OPERATION decision=refuse reason=root_required euid=$EUID"
    fail "System $OPERATION requires root privileges. Run: $(archive_command "$SCRIPT_DIR/${0##*/}")"
  fi
  command -v sha256sum >/dev/null || fail "Cannot verify the archive without sha256sum."
  command -v flock >/dev/null || fail "Cannot serialize archive operations without flock."
  lock_archive
  RECORD="WindShare archive $APP_ID $MODE"
  RECEIPT_STATE=absent
  if exists "$RECEIPT"; then
    if ! regular "$RECEIPT" || ! IFS= read -r header < "$RECEIPT"; then
      fail "Unreadable installation record at $RECEIPT. Existing files preserved."
    fi
    if [[ "$header" == "$RECORD" ]]; then
      RECEIPT_STATE=committed
    elif [[ "$header" == "$RECORD pending "* ]]; then
      TRANSACTION="${header#"$RECORD pending "}"
      [[ "${#TRANSACTION}" == "${#TOKEN_TEMPLATE}" && "$TRANSACTION" =~ ^[a-zA-Z0-9]+$ ]] ||
        fail "Invalid pending installation at $RECEIPT. Existing files preserved."
      RECEIPT_STATE=pending
      trace "action=recover transaction=$TRANSACTION"
    else
      fail "Unrecognized installation record at $RECEIPT. Existing files preserved."
    fi
  fi
  load_extension_dirs
  if [[ "$RECEIPT_STATE" == pending ]]; then discard_stage; fi
  trace "action=inspect state=$RECEIPT_STATE"
}

owned_fingerprint() {
  local fingerprint
  [[ "$RECEIPT_STATE" != absent ]] && regular "$SYSTEM_ROOT$1" || return 1
  fingerprint="$(cd "${SYSTEM_ROOT:-/}" && sha256sum -- "${1#/}")" || return 1
  grep -Fxq -- "$fingerprint" "$RECEIPT" || return 1
  printf '%s\n' "$fingerprint"
}

matches_file() { owned_fingerprint "$1" >/dev/null; }

matches_link() {
  local target
  [[ -L "$SYSTEM_ROOT$1" ]] && IFS= read -r -d '' target < <(readlink -z -- "$SYSTEM_ROOT$1") &&
    [[ "$target" == "$2" ]]
}

refresh_caches() {
  [[ -z "$SYSTEM_ROOT" ]] || return 0
  if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database -q "$SHARE_DIR/applications" || true
  fi
  if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -q -t -f "$SHARE_DIR/icons/hicolor" || true
  fi
}
