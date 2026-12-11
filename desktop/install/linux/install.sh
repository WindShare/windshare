#!/usr/bin/env bash
set -euo pipefail
# Prevent Bash 5.2+ from expanding '&' in template replacements when $HOME contains '&'.
shopt -u patsub_replacement 2>/dev/null || true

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

# System installs must remain world-readable even under restrictive root umasks.
if [[ "$MODE" == "system" ]]; then
  umask 022
fi

detect_nautilus_ext_dir() {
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
    if [[ -d "$candidate" ]]; then
      printf '%s\n' "$candidate"
      return
    fi
  done
  printf '/usr/lib/%s/nautilus/extensions-4\n' "$MULTIARCH"
}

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
  local mode="$5"
  local content
  content="$(<"$template_path")"
  printf '%s\n' "${content//"$placeholder"/$replacement}" > "$destination"
  chmod "$mode" "$destination"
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

write_entries() {
  local share_dir="$1"
  local exe_path="$2"
  local exec_quoted
  exec_quoted="$(quote_desktop "$exe_path")"

  mkdir -p \
    "$share_dir/applications" \
    "$share_dir/kio/servicemenus" \
    "$share_dir/kservices5/ServiceMenus" \
    "$share_dir/nemo/actions"
  render_template \
    "$SCRIPT_DIR/templates/app.desktop.in" \
    "@WINDSHARE_EXEC@" \
    "$exec_quoted" \
    "$share_dir/applications/${APP_ID}.desktop" \
    0644

  # KDE's KDesktopFile::isAuthorizedDesktopFile requires user-owned
  # kio/servicemenus entries to be executable; root-owned system entries do not.
  local service_menu_mode=0644
  if [[ "$MODE" == "user" ]]; then
    service_menu_mode=0755
  fi
  render_template \
    "$SCRIPT_DIR/templates/dolphin-kf6.desktop.in" \
    "@WINDSHARE_EXEC@" \
    "$exec_quoted" \
    "$share_dir/kio/servicemenus/${SERVICE_MENU_NAME}" \
    "$service_menu_mode"

  # Write the Plasma 5 menu unconditionally: clean Plasma 5 accounts do not
  # pre-create ~/.local/share/kservices5/ServiceMenus, and KF5 >= 5.85 / KF6
  # deduplicate matching basenames against kio/servicemenus.
  render_template \
    "$SCRIPT_DIR/templates/dolphin-kf5.desktop.in" \
    "@WINDSHARE_EXEC@" \
    "$exec_quoted" \
    "$share_dir/kservices5/ServiceMenus/${SERVICE_MENU_NAME}" \
    "$service_menu_mode"

  render_template \
    "$SCRIPT_DIR/templates/nemo.nemo_action.in" \
    "@WINDSHARE_EXEC@" \
    "$exec_quoted" \
    "$share_dir/nemo/actions/${NEMO_ACTION_NAME}" \
    0644
}

install_icons() {
  local icons_root="$1"
  # Install only WindShare's known hicolor assets so system installs never mutate
  # permissions across unrelated entries under /usr/share/icons/hicolor.
  local size
  for size in "${ICON_SIZES[@]}"; do
    install -D -m 0644 \
      "$SCRIPT_DIR/icons/hicolor/${size}/apps/${APP_ID}.png" \
      "${icons_root}/hicolor/${size}/apps/${APP_ID}.png"
  done
  install -D -m 0644 \
    "$SCRIPT_DIR/icons/hicolor/scalable/apps/${APP_ID}.svg" \
    "${icons_root}/hicolor/scalable/apps/${APP_ID}.svg"
}

warn_shadowing_user_install() {
  case "${SUDO_USER:-}" in
    ""|root|-*|*:*|*/*) return 0 ;;
  esac
  local user_home=""
  if command -v getent >/dev/null 2>&1; then
    user_home="$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6 || true)"
  fi
  if [[ -z "$user_home" && -r /etc/passwd ]] && command -v awk >/dev/null 2>&1; then
    user_home="$(awk -F: '$1 == ENVIRON["SUDO_USER"] { print $6; exit }' /etc/passwd 2>/dev/null || true)"
  fi
  if [[ -z "$user_home" || ! -d "$user_home" ]]; then
    return 0
  fi
  user_home="${user_home%/}"
  local user_app_dir="${user_home}/.local/lib/windshare/${CHANNEL}"
  local shadowed=0
  if [[ -d "$user_app_dir" ]]; then
    shadowed=1
  else
    local rel_file
    for rel_file in \
      ".local/share/applications/${APP_ID}.desktop" \
      ".local/share/kio/servicemenus/${SERVICE_MENU_NAME}" \
      ".local/share/kservices5/ServiceMenus/${SERVICE_MENU_NAME}" \
      ".local/share/nemo/actions/${NEMO_ACTION_NAME}" \
      ".local/share/nautilus/scripts/${SCRIPT_NAME}"; do
      if [[ -e "${user_home}/${rel_file}" || -L "${user_home}/${rel_file}" ]]; then
        shadowed=1
        break
      fi
    done
  fi
  if [[ "$shadowed" -eq 1 ]]; then
    printf '%s\n' "Warning: a current-user WindShare (${CHANNEL}) installation exists for ${SUDO_USER} and will shadow the system install." >&2
    if [[ -x "${user_app_dir}/uninstall.sh" ]]; then
      printf '%s\n' "Run '${user_app_dir}/uninstall.sh --user' (as ${SUDO_USER}) to remove duplicate menus and stale desktop entries." >&2
    else
      printf '%s\n' "Remove stale WindShare entries under '${user_home}/.local/share' (as ${SUDO_USER}) to avoid duplicate menus or shadowed launchers." >&2
    fi
  fi
}

SYSTEM_ROOT=""
if [[ "$MODE" == "system" ]]; then
  SYSTEM_ROOT="${DESTDIR:-}"
  SYSTEM_ROOT="${SYSTEM_ROOT%/}"
  APP_DIR="/usr/lib/${INSTALL_SUBDIR}"
  BIN_DIR="/usr/bin"
  SHARE_DIR="/usr/share"
else
  APP_DIR="${HOME}/.local/lib/windshare/${CHANNEL}"
  BIN_DIR="${HOME}/.local/bin"
  SHARE_DIR="${XDG_DATA_HOME:-${HOME}/.local/share}"
fi

TARGET_APP_DIR="${SYSTEM_ROOT}${APP_DIR}"
TARGET_BIN_DIR="${SYSTEM_ROOT}${BIN_DIR}"
TARGET_SHARE_DIR="${SYSTEM_ROOT}${SHARE_DIR}"

mkdir -p "$TARGET_APP_DIR" "$TARGET_BIN_DIR"
install -m 0755 "$SCRIPT_DIR/windshare" "$TARGET_APP_DIR/windshare"
install -m 0755 "$SCRIPT_DIR/libwindshare_host.so" "$TARGET_APP_DIR/libwindshare_host.so"
install -m 0755 "$SCRIPT_DIR/libwindshare_shell.so" "$TARGET_APP_DIR/libwindshare_shell.so"
install -m 0644 "$SCRIPT_DIR/LICENSE" "$TARGET_APP_DIR/LICENSE"
install -m 0644 "$SCRIPT_DIR/README.txt" "$TARGET_APP_DIR/README.txt"
install -m 0644 "$SCRIPT_DIR/install-meta.sh" "$TARGET_APP_DIR/install-meta.sh"
install -m 0755 "$SCRIPT_DIR/uninstall.sh" "$TARGET_APP_DIR/uninstall.sh"
install -m 0755 "$SCRIPT_DIR/thunar-uca.py" "$TARGET_APP_DIR/thunar-uca.py"

ln -sfn "$APP_DIR/windshare" "$TARGET_BIN_DIR/${BIN_NAME}"
install_icons "$TARGET_SHARE_DIR/icons"
write_entries "$TARGET_SHARE_DIR" "$APP_DIR/windshare"

NAUTILUS_EXT_DIR="$(detect_nautilus_ext_dir)"
if [[ "$MODE" == "system" ]]; then
  TARGET_NAUTILUS_EXT_DIR="${SYSTEM_ROOT}${NAUTILUS_EXT_DIR}"
  mkdir -p "$TARGET_NAUTILUS_EXT_DIR"
  ln -sfn "$APP_DIR/libwindshare_shell.so" "$TARGET_NAUTILUS_EXT_DIR/${NAUTILUS_LIB_NAME}"
  echo "Installed native GNOME Files (Nautilus 43+) extension: ${TARGET_NAUTILUS_EXT_DIR}/${NAUTILUS_LIB_NAME}"
  echo "If GNOME Files (Nautilus 43+) is already running, run 'nautilus -q' to load the new context menu."
  if [[ -z "$SYSTEM_ROOT" ]]; then
    warn_shadowing_user_install
  fi
else
  # Skip the Nautilus script fallback if the matching channel's native system
  # extension is already installed, avoiding duplicate context menu entries.
  if [[ ! -e "$NAUTILUS_EXT_DIR/${NAUTILUS_LIB_NAME}" ]]; then
    mkdir -p "$TARGET_SHARE_DIR/nautilus/scripts"
    render_template \
      "$SCRIPT_DIR/templates/nautilus-script.sh.in" \
      "@WINDSHARE_EXEC_SH@" \
      "$(quote_shell "$APP_DIR/windshare")" \
      "$TARGET_SHARE_DIR/nautilus/scripts/${SCRIPT_NAME}" \
      0755
    echo "Installed user Nautilus script fallback (Scripts submenu)."
    echo "For top-level GNOME Files (Nautilus 43+) menus, uninstall this user install first (${APP_DIR}/uninstall.sh --user), then run 'sudo ./install.sh --system' or install the .deb (note: system installs do not configure XFCE Thunar)."
  fi

  THUNAR_UCA="${XDG_CONFIG_HOME:-${HOME}/.config}/Thunar/uca.xml"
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
fi

if [[ -z "$SYSTEM_ROOT" ]]; then
  if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database -q "$TARGET_SHARE_DIR/applications" || true
  fi
  if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -q -t -f "$TARGET_SHARE_DIR/icons/hicolor" || true
  fi
fi

echo "WindShare (${CHANNEL}) installed to ${TARGET_APP_DIR}."
echo "Remove with: ${APP_DIR}/uninstall.sh --${MODE}"
