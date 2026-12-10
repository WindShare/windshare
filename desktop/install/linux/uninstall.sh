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

detect_nautilus_ext_dir() {
  if command -v pkg-config >/dev/null 2>&1; then
    local pc_dir
    pc_dir="$(pkg-config --variable=extensiondir libnautilus-extension-4 2>/dev/null || true)"
    if [[ -n "$pc_dir" ]]; then
      printf '%s\n' "$pc_dir"
      return
    fi
  fi
  printf '\n'
}

if [[ "$MODE" == "system" ]]; then
  APP_DIR="/usr/lib/${INSTALL_SUBDIR}"
  BIN_DIR="/usr/bin"
  SHARE_DIR="/usr/share"
else
  APP_DIR="${HOME}/.local/lib/windshare/${CHANNEL}"
  BIN_DIR="${HOME}/.local/bin"
  SHARE_DIR="${XDG_DATA_HOME:-${HOME}/.local/share}"
fi

rm -f "$BIN_DIR/${BIN_NAME}"
rm -f "$SHARE_DIR/applications/${APP_ID}.desktop"
rm -f "$SHARE_DIR/kio/servicemenus/${SERVICE_MENU_NAME}"
rm -f "$SHARE_DIR/kservices5/ServiceMenus/${SERVICE_MENU_NAME}"
rm -f "$SHARE_DIR/nemo/actions/${NEMO_ACTION_NAME}"
rm -f "$SHARE_DIR/nautilus/scripts/${SCRIPT_NAME}"

for size in 16x16 24x24 32x32 48x48 128x128 256x256; do
  rm -f "$SHARE_DIR/icons/hicolor/${size}/apps/${APP_ID}.png"
done
rm -f "$SHARE_DIR/icons/hicolor/scalable/apps/${APP_ID}.svg"

if [[ "$MODE" == "system" ]]; then
  PKG_NAUTILUS_DIR="$(detect_nautilus_ext_dir)"
  if [[ -n "$PKG_NAUTILUS_DIR" ]]; then
    rm -f "${PKG_NAUTILUS_DIR}/${NAUTILUS_LIB_NAME}"
  fi
  for candidate in \
    "/usr/lib/${MULTIARCH}/nautilus/extensions-4/${NAUTILUS_LIB_NAME}" \
    "/usr/lib64/nautilus/extensions-4/${NAUTILUS_LIB_NAME}" \
    "/usr/lib/nautilus/extensions-4/${NAUTILUS_LIB_NAME}"; do
    rm -f "$candidate"
  done
  echo "If GNOME Files (Nautilus) is running, run 'nautilus -q' to unload the removed extension."
else
  THUNAR_UCA="${XDG_CONFIG_HOME:-${HOME}/.config}/Thunar/uca.xml"
  if command -v python3 >/dev/null 2>&1 && [[ -f "$APP_DIR/thunar-uca.py" ]]; then
    python3 "$APP_DIR/thunar-uca.py" remove "$THUNAR_UCA" "$THUNAR_UNIQUE_ID" || true
  fi
  # Reset channel-scoped SuperShare state on user uninstall (matching Windows uninstall.ps1)
  # while preserving roaming sharing settings under ~/.config/windshare.
  rm -f "${SHARE_DIR}/windshare/desktop/${CHANNEL}/supershare"
fi

if command -v update-desktop-database >/dev/null 2>&1; then
  update-desktop-database -q "$SHARE_DIR/applications" || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
  gtk-update-icon-cache -q -t -f "$SHARE_DIR/icons/hicolor" || true
fi

rm -rf "$APP_DIR"
echo "WindShare (${CHANNEL}) removed. Saved configuration under ~/.config/windshare was kept."
