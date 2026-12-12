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
    printf '"%s"' "$value"
  else
    printf '%s' "$value"
  fi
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
  render_template "$templates/app.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/app"
  render_template "$templates/dolphin-kf6.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/kf6"
  render_template "$templates/dolphin-kf5.desktop.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/kf5"
  render_template "$templates/nemo.nemo_action.in" @WINDSHARE_EXEC@ "$exe" "$GENERATED/nemo"
  render_template "$templates/nautilus-script.sh.in" @WINDSHARE_EXEC_SH@ \
    "$(quote_shell "$APP_DIR/windshare")" "$GENERATED/nautilus"
}

# Check the entire installation before replacing even the first file. A
# customized launcher must not leave a half-upgraded application behind.
check_destinations() {
  local path
  for path in "${!FILE_SOURCE[@]}"; do
    regular "${FILE_SOURCE[$path]}" || fail "Missing archive file: ${FILE_SOURCE[$path]}"
    if exists "$SYSTEM_ROOT$path" && ! matches_file "$path"; then
      fail "Cannot confirm ownership of $SYSTEM_ROOT$path. Move it aside before installing."
    fi
  done
  for path in "${!LINK_TARGET[@]}"; do
    if exists "$SYSTEM_ROOT$path" && ! matches_link "$path"; then
      fail "Existing command or extension at $SYSTEM_ROOT$path. Move it aside before installing."
    fi
  done
}

install_archive() {
  local path
  local -a installed=()
  for path in "${!FILE_SOURCE[@]}"; do
    install -DT -m "${FILE_MODE[$path]}" -- "${FILE_SOURCE[$path]}" "$SYSTEM_ROOT$path"
    installed+=("${path#/}")
  done
  for path in "${!LINK_TARGET[@]}"; do
    mkdir -p -- "$SYSTEM_ROOT${path%/*}"
    ln -sfnT -- "${LINK_TARGET[$path]}" "$SYSTEM_ROOT$path"
  done
  PENDING="$(mktemp -- "$RECEIPT.XXXXXXXX")"
  {
    printf '%s\n' "$RECORD"
    (cd "${SYSTEM_ROOT:-/}" && sha256sum -- "${installed[@]}")
  } > "$PENDING"
  mv -fT -- "$PENDING" "$RECEIPT"
  PENDING=""
  trace "action=installed files=${#installed[@]} links=${#LINK_TARGET[@]}"
}

GENERATED="$(mktemp -d)"
PENDING=""
trap 'rm -f -- "$GENERATED"/*; rmdir -- "$GENERATED"; if [[ -n "$PENDING" ]]; then rm -f -- "$PENDING"; fi' EXIT
plan_archive "$GENERATED"
inspect_archive
prepare_assets
# The system extension supersedes the per-user Scripts entry on an upgrade.
if [[ "$MODE" == user && -e "$NAUTILUS_EXT_DIR/$NAUTILUS_LIB_NAME" ]]; then
  unset 'FILE_SOURCE[$NAUTILUS_SCRIPT]'
fi
check_destinations
if [[ "$MODE" == user && -z "${FILE_SOURCE[$NAUTILUS_SCRIPT]:-}" ]] && matches_file "$NAUTILUS_SCRIPT"; then
  rm -f -- "$NAUTILUS_SCRIPT"
fi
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
echo "Remove with: ${APP_DIR}/uninstall.sh --${MODE}"
