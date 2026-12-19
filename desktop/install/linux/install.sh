#!/usr/bin/env bash
set -euo pipefail
# Prevent Bash 5.2+ from expanding '&' in template replacements when $HOME contains '&'.
shopt -u patsub_replacement 2>/dev/null || true

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=installation.sh
source "$SCRIPT_DIR/installation.sh"
# shellcheck source=/dev/null
source "$SCRIPT_DIR/templates/shadow-check.sh"
select_installation install "$@"

quote_desktop() {
  # Escape `%` unconditionally so desktop launchers and file managers never expand
  # field codes inside executable paths, whether quoted or unquoted.
  local value="${1//%/%%}"
  if [[ "$value" =~ [[:space:]\"\'\\\`\$\<\>\~\|\&\;\*\?\#\(\)] ]]; then
    value="${value//\\/\\\\}"
    value="${value//\"/\\\"}"
    value="${value//\$/\\\$}"
    value="${value//\`/\\\`}"
    value="\"$value\""
  fi

  # The desktop string decoder runs first. Preserve Exec escapes through that pass.
  value="${value//\\/\\\\}"
  value="${value//$'\n'/\\n}"
  value="${value//$'\r'/\\r}"
  value="${value//$'\t'/\\t}"
  printf '%s' "$value"
}

quote_shell() {
  local value="$1"
  printf "'%s'" "${value//\'/\'\\\'\'}"
}

render_template() {
  local template_path="$1"
  local placeholder="$2"
  local replacement="$3"
  local destination="$4"
  local content
  content="$(<"$template_path")"
  printf '%s\n' "${content//"$placeholder"/$replacement}" > "$destination"
}

preferred_locale() {
  local primary="${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}"
  case "$primary" in
    C|POSIX|C.*)
      printf '%s\n' "$primary"
      return
      ;;
  esac
  if [[ -n "${LANGUAGE:-}" ]]; then
    local first="${LANGUAGE%%:*}"
    if [[ -n "$first" ]]; then
      printf '%s\n' "$first"
      return
    fi
  fi
  printf '%s\n' "$primary"
}

prepare_assets() {
  local templates="$SCRIPT_DIR/templates" exe
  exe="$(quote_desktop "$APP_DIR/windshare")"
  cat "$SCRIPT_DIR/install-meta.sh" > "$GENERATED/install-meta.sh"
  printf 'INSTALL_SCOPE=%s\n' "$MODE" >> "$GENERATED/install-meta.sh"
  if [[ "$MODE" == system ]]; then
    # Publish both locations before creating any links. A retry can then
    # recover every live destination even if the next probe changes again.
    printf '%s\n' "$NAUTILUS_EXT_DIR" "${RETIRING_EXT_DIRS[@]}" > "${FILE_SOURCE[$NAUTILUS_RECORD]}"
  fi
  render_template "$templates/app.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/app"
  render_template "$templates/dolphin-kf6.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/kf6"
  render_template "$templates/dolphin-kf5.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/kf5"
  render_template "$templates/nemo.nemo_action.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/nemo"
  render_template "$templates/nautilus-script.sh.in" @WINDSHARE_EXEC_SH@ \
    "$(quote_shell "$APP_DIR/windshare")" "$GENERATED/nautilus"
}

# Only carry forward files that still match on disk. Retrying with a newer
# archive must neither lose evidence of a half-upgrade nor trust all past plans.
check_destinations() {
  local path fingerprint
  command -v cmp >/dev/null || fail "Cannot verify staged files without cmp."
  for path in "${!FILE_SOURCE[@]}"; do
    regular "${FILE_SOURCE[$path]}" || fail "Missing archive file: ${FILE_SOURCE[$path]}"
    if exists "$SYSTEM_ROOT$path"; then
      fingerprint="$(owned_fingerprint "$path")" ||
        fail "Cannot confirm ownership of $SYSTEM_ROOT$path. Move it aside before installing."
      PREVIOUS+=("$fingerprint")
    fi
  done
  for path in "${!LINK_TARGET[@]}"; do
    if exists "$SYSTEM_ROOT$path" && ! matches_link "$path" "${LINK_TARGET[$path]}"; then
      fail "Existing command or extension at $SYSTEM_ROOT$path. Move it aside before installing."
    fi
  done
}

write_receipt() {
  local state="$1" header="$RECORD" next
  shift
  if [[ "$state" == pending ]]; then
    STAGED_FILE="$(mktemp -- "$RECEIPT.$TOKEN_TEMPLATE")"
    TRANSACTION="${STAGED_FILE##*.}"
    header="$RECORD pending $TRANSACTION"
  else
    # A kill just before the commit rename must leave a discoverable sibling.
    next="$(stage_path "$RECEIPT")"
    (umask 077; set -C; : > "$next") || fail "Cannot stage receipt at $next."
    STAGED_FILE="$next"
  fi
  {
    printf '%s\n' "$header"
    if (( $# )); then printf '%s\n' "$@"; fi
  } > "$STAGED_FILE"
  mv -fT -- "$STAGED_FILE" "$RECEIPT"
  STAGED_FILE=""
  RECEIPT_STATE="$state"
}

publish_file() {
  local path="$1" source="${FILE_SOURCE[$1]}" stage fingerprint
  stage="$(stage_path "$path")"
  if exists "$SYSTEM_ROOT$stage"; then fail "Staging file already exists at $SYSTEM_ROOT$stage."; fi
  STAGED_FILE="$SYSTEM_ROOT$stage"
  install -DT -m "${FILE_MODE[$path]}" -- "$source" "$STAGED_FILE"
  cmp -s -- "$source" "$STAGED_FILE" || fail "Incomplete copy of $source."
  fingerprint="$(cd "${SYSTEM_ROOT:-/}" && sha256sum -- "${stage#/}")"
  # Only the controlled basename changes on rename. Keep sha256sum's escaping
  # of the parent, including any newlines or backslashes in HOME.
  fingerprint="${fingerprint%/*}/${path##*/}"
  # Append before rename so even a process killed immediately after publication
  # leaves proof of the new bytes. No unprepared destination gets a fingerprint.
  printf '%s\n' "$fingerprint" >> "$RECEIPT"
  mv -fT -- "$STAGED_FILE" "$SYSTEM_ROOT$path"
  STAGED_FILE=""
  PUBLISHED["$path"]="$fingerprint"
}

retire_extensions() {
  local dir path
  for dir in "${RETIRING_EXT_DIRS[@]}"; do
    path="$dir/$NAUTILUS_LIB_NAME"
    if matches_link "$path" "$NAUTILUS_TARGET"; then
      rm -- "$SYSTEM_ROOT$path"
      trace "action=retire_extension transaction=$TRANSACTION"
    elif exists "$SYSTEM_ROOT$path"; then
      echo "Kept changed extension at $SYSTEM_ROOT$path." >&2
    fi
  done
  # The pending receipt covers either version across this final rename.
  printf '%s\n' "$NAUTILUS_EXT_DIR" > "${FILE_SOURCE[$NAUTILUS_RECORD]}"
  publish_file "$NAUTILUS_RECORD"
}

install_archive() {
  local path
  write_receipt pending "${PREVIOUS[@]}" "${RETIRING[@]}"
  trace "action=publishing transaction=$TRANSACTION files=${#FILE_SOURCE[@]}"
  for path in "${!FILE_SOURCE[@]}"; do
    publish_file "$path"
  done
  for path in "${!LINK_TARGET[@]}"; do
    if matches_link "$path" "${LINK_TARGET[$path]}"; then continue; fi
    mkdir -p -- "$SYSTEM_ROOT${path%/*}"
    ln -sT -- "${LINK_TARGET[$path]}" "$SYSTEM_ROOT$path"
  done
  if (( ${#RETIRING_EXT_DIRS[@]} )); then retire_extensions; fi
  # Keep the old fallback's proof through commit so an interrupted retirement
  # can be finished by a later install or uninstall.
  write_receipt committed "${PUBLISHED[@]}" "${RETIRING[@]}"
  trace "action=installed transaction=$TRANSACTION files=${#PUBLISHED[@]} links=${#LINK_TARGET[@]}"
  if (( ${#RETIRING[@]} )); then
    if matches_file "$NAUTILUS_SCRIPT"; then rm -- "$NAUTILUS_SCRIPT"; fi
    write_receipt committed "${PUBLISHED[@]}"
  fi
}

cleanup_install() {
  if [[ -n "$STAGED_FILE" ]]; then rm -f -- "$STAGED_FILE"; fi
  if [[ "${RECEIPT_STATE:-}" == pending ]]; then
    trace "action=interrupted transaction=$TRANSACTION"
  fi
  rm -f -- "$GENERATED"/*
  rmdir -- "$GENERATED"
}

GENERATED="$(mktemp -d)"
STAGED_FILE=""
trap cleanup_install EXIT
declare -a PREVIOUS=() RETIRING=()
declare -A PUBLISHED=()
plan_archive "$GENERATED"
inspect_archive
prepare_assets
# The system extension supersedes the per-user Scripts entry on an upgrade.
if [[ "$MODE" == user && -e "$NAUTILUS_EXT_DIR/$NAUTILUS_LIB_NAME" ]]; then
  unset 'FILE_SOURCE[$NAUTILUS_SCRIPT]'
  if fingerprint="$(owned_fingerprint "$NAUTILUS_SCRIPT")"; then
    RETIRING+=("$fingerprint")
  fi
fi
check_destinations
install_archive

if [[ "$MODE" == system ]]; then
  echo "Installed native GNOME Files (Nautilus 43+) extension: $SYSTEM_ROOT$NAUTILUS_EXT_DIR/$NAUTILUS_LIB_NAME"
  echo "If GNOME Files (Nautilus 43+) is running, run 'nautilus -q' to load the new context menu."
  if [[ -z "$SYSTEM_ROOT" ]]; then
    warn_shadowing_user_install || true
  fi
else
  if [[ -n "${FILE_SOURCE[$NAUTILUS_SCRIPT]:-}" ]]; then
    echo "Installed user Nautilus script fallback (Scripts submenu)."
    echo "For top-level GNOME Files (Nautilus 43+) menus, uninstall this user install first (${APP_DIR}/uninstall.sh --user), then run 'sudo ./install.sh --system' or install the .deb (note: system installs do not configure XFCE Thunar)."
  fi

  if command -v python3 >/dev/null 2>&1 && { command -v thunar >/dev/null 2>&1 || [[ -f "$THUNAR_UCA" ]]; }; then
    LABEL="$ACTION_LABEL_EN"
    case "$(preferred_locale)" in
      zh*|ZH*) LABEL="$ACTION_LABEL_ZH" ;;
    esac
    # Keep optional Thunar integration best-effort so malformed user XML never
    # leaves the core desktop install without refreshed desktop/icon caches.
    if ! python3 "$TARGET_APP_DIR/thunar-uca.py" install "$THUNAR_UCA" "$THUNAR_UNIQUE_ID" "$LABEL" "$APP_ID" "$APP_DIR/windshare"; then
      echo "Warning: skipped XFCE Thunar integration; check ${THUNAR_UCA} and re-run install.sh after fixing it." >&2
    fi
  fi

  warn_shadowing_system_install "" "${NAUTILUS_EXT_DIR}/${NAUTILUS_LIB_NAME}" || true
fi

refresh_caches

echo "WindShare (${CHANNEL}) installed to ${TARGET_APP_DIR}."
echo "Remove with: $(archive_command "$TARGET_APP_DIR/uninstall.sh")"
