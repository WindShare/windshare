#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=installation.sh
source "$SCRIPT_DIR/installation.sh"
# shellcheck source=recovery.sh
source "$SCRIPT_DIR/recovery.sh"
# shellcheck source=upgrade.sh
source "$SCRIPT_DIR/upgrade.sh"
select_installation install "$@"

[[ -d "$SCRIPT_DIR/$APP_NAME" && ! -L "$SCRIPT_DIR/$APP_NAME" ]] || fail "Missing application bundle: $APP_NAME"
[[ ! -L "$SUPPORT_ROOT" && ! -L "$SUPPORT" ]] || fail "Refusing linked installation directory: $SUPPORT"
mkdir -p "$SYSTEM_ROOT$APP_PARENT" "$SUPPORT"
lock_installation
recover_upgrade
if ! exists "$RECEIPT" && exists "$SUPPORT/install-meta.sh"; then
  fail "Older installation without a receipt. Back up and move aside $APP, $SUPPORT and the old WindShare launcher at $CLI if present. Keep custom commands and personal data. Then retry."
fi
inspect_installation
if [[ "$APP_STATE" == unmanaged ]]; then
  fail "Cannot confirm ownership of $APP. Move it aside before installing. No application was replaced."
fi
[[ "$RECORD" != unknown ]] || fail "Unrecognized installation files in $SUPPORT. Existing files preserved."
previous="$RECORD $APP_STATE $CLI_STATE"

begin_upgrade
prepare_app
prepare_launcher
prepare_support
# Copying and signature verification may take time. A user could have changed
# the destinations while the new application was being prepared.
inspect_installation
[[ "$previous" == "$RECORD $APP_STATE $CLI_STATE" ]] || fail "Installation changed while staging. Retry installation."
publish_upgrade
unlock_installation

if [[ -z "$SYSTEM_ROOT" ]]; then
  if [[ -x "$LSREGISTER" ]]; then run_for_gui_user "$LSREGISTER" -f "$APP"; fi
  if [[ -x "$PBS" ]]; then run_for_gui_user "$PBS" -flush; fi
  peer="$(other_installation)"
  if [[ -n "$peer" ]]; then
    echo "Warning: another installation at $peer may compete with this installation." >&2
  fi
fi

echo "WindShare ($CHANNEL) installed to $APP."
if [[ "$NEW_CLI_HASH" == skipped ]]; then
  echo "Kept existing command at $CLI. WindShare CLI launcher installation skipped." >&2
elif [[ -z "$SYSTEM_ROOT" && "$MODE" == user && ":$PATH:" != *":$BIN_DIR:"* ]]; then
  echo "Note: CLI launcher installed at $CLI. Add $BIN_DIR to your PATH to run '$BIN_NAME' from Terminal."
fi
echo "Finder integration:"
echo "  - Dock / open -a: Drag files or folders onto the WindShare Dock icon, or run: open -a \"${APP_NAME%.app}\" <paths>"
echo "  - Services menu & shortcut: Right-click files/folders -> Services -> Share with WindShare."
echo "  - In-app sharing: Drop files or folders into the WindShare window or pick them directly."
if [[ "$MODE" == system ]]; then
  echo "Remove with: sudo \"$SUPPORT/uninstall.sh\" --system"
else
  echo "Remove with: \"$SUPPORT/uninstall.sh\" --user"
fi
