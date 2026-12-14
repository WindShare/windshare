#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=installation.sh
source "$SCRIPT_DIR/installation.sh"
select_installation uninstall "$@"

if [[ -d "$SUPPORT" && ! -L "$SUPPORT" && ! -L "$SUPPORT_ROOT" ]]; then
  lock_installation
  if exists "$JOURNAL"; then
    fail "Interrupted upgrade in $SUPPORT. Re-run the archive installer with --$MODE before uninstalling."
  fi
fi
inspect_installation
if [[ "$RECORD" != managed ]]; then
  if [[ "$RECORD" == unknown || "$APP_STATE" == unmanaged ]]; then
    fail "Cannot confirm ownership at $APP or $SUPPORT. Existing files preserved."
  fi
  peer="$(other_installation)"
  if [[ -n "$peer" ]]; then
    if [[ "$MODE" == user ]]; then
      note="a system installation exists at $peer. Run: $(installation_command "$SCRIPT_DIR/uninstall.sh" system)"
    else
      note="a user installation exists at $peer. Run without sudo: $(installation_command "$SCRIPT_DIR/uninstall.sh" user)"
    fi
    if [[ "$AUTO" == 1 ]]; then fail "No $MODE installation of WindShare ($CHANNEL) found, but $note"; fi
    echo "Note: $note" >&2
  fi
  echo "WindShare ($CHANNEL) is not installed at $APP (nothing to remove)."
  exit 0
fi

if [[ "$APP_STATE" == managed ]]; then
  if [[ -z "$SYSTEM_ROOT" && -x "$LSREGISTER" ]]; then run_for_gui_user "$LSREGISTER" -u "$APP"; fi
  rm -rf -- "$APP"
elif [[ "$APP_STATE" == unmanaged ]]; then
  echo "Kept changed application at $APP." >&2
fi
if [[ "$CLI_STATE" == managed ]]; then
  rm -f -- "$CLI"
elif [[ "$CLI_STATE" == unmanaged ]]; then
  echo "Kept existing command at $CLI." >&2
fi

# Preferences are shared across channels. SuperShare activation follows the user and channel.
# Both outlive this installation, so cleanup stops at the receipt and its managed components.
for file in "${SUPPORT_FILES[@]}" receipt; do rm -f -- "$SUPPORT/$file"; done
rmdir "$SUPPORT" "$SUPPORT_ROOT" 2>/dev/null || true
unlock_installation
if [[ -z "$SYSTEM_ROOT" && "$APP_STATE" == managed && -x "$PBS" ]]; then run_for_gui_user "$PBS" -flush; fi
trace "action=removed app=$APP_STATE launcher=$CLI_STATE"
echo "Removed WindShare ($CHANNEL) installation records and managed components from the $MODE scope."
