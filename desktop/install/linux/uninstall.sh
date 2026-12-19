#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=installation.sh
source "$SCRIPT_DIR/installation.sh"
select_installation uninstall "$@"
plan_archive "$SCRIPT_DIR"
inspect_archive

if [[ "$RECEIPT_STATE" == absent ]] && exists "$TARGET_APP_DIR/windshare"; then
  fail "No matching archive record for $TARGET_APP_DIR. Existing files preserved."
fi

# A re-extracted archive can recover the action by its channel-specific ID.
# Do not execute a helper found in an unverified installation directory.
if [[ "$MODE" == user && -f "$THUNAR_UCA" ]] && command -v python3 >/dev/null; then
  if regular "$SCRIPT_DIR/thunar-uca.py" &&
      { [[ "$INSTALL_SCOPE" == archive ]] || matches_file "$APP_DIR/thunar-uca.py"; }; then
    python3 "$SCRIPT_DIR/thunar-uca.py" remove "$THUNAR_UCA" "$THUNAR_UNIQUE_ID" || true
  fi
fi

removed=0
removed_app=0
for path in "${!LINK_TARGET[@]}"; do
  exists "$SYSTEM_ROOT$path" || continue
  if matches_link "$path" "${LINK_TARGET[$path]}"; then
    rm -- "$SYSTEM_ROOT$path"
    ((++removed))
  else
    echo "Kept changed command or extension at $SYSTEM_ROOT$path." >&2
  fi
done
if [[ "$RECEIPT_STATE" != absent ]]; then
  for path in "${!FILE_SOURCE[@]}"; do
    exists "$SYSTEM_ROOT$path" || continue
    if matches_file "$path"; then
      rm -- "$SYSTEM_ROOT$path"
      ((++removed))
      if [[ "$path" == "$APP_DIR/windshare" ]]; then removed_app=1; fi
    else
      echo "Kept changed file at $SYSTEM_ROOT$path." >&2
    fi
  done
  rm -- "$RECEIPT"
  rmdir -- "$TARGET_APP_DIR/THIRD_PARTY_LICENSES" "$TARGET_APP_DIR" 2>/dev/null || true
fi

# Activation is shared by all installations of this channel for this user.
# Cleaning stale integration alone must never consume it.
if [[ "$MODE" == user && "$removed_app" == 1 &&
      ! -e "/usr/lib/$INSTALL_SUBDIR/windshare" && ! -e "$NAUTILUS_EXT_DIR/$NAUTILUS_LIB_NAME" ]]; then
  state="$SHARE_DIR/windshare/desktop/$CHANNEL"
  if [[ ! -L "$SHARE_DIR/windshare" && ! -L "$SHARE_DIR/windshare/desktop" && ! -L "$state" ]] &&
      regular "$state/supershare"; then
    rm -- "$state/supershare"
    trace "action=reset_activation"
  fi
fi

trace "action=uninstall removed=$removed removed_app=$removed_app"
if (( removed == 0 )); then
  echo "No matching WindShare ($CHANNEL) archive files to remove."
else
  refresh_caches
  echo "Removed $removed managed WindShare ($CHANNEL) files. Saved configuration was kept."
  if [[ "$MODE" == system ]]; then
    echo "If GNOME Files (Nautilus 43+) is running, run 'nautilus -q' to unload the removed extension."
  fi
fi
