#!/usr/bin/env bash

begin_upgrade() {
  local stage
  LAUNCHER_PLAN=skip
  if [[ "$CLI_STATE" != unmanaged ]]; then
    mkdir -p "$SYSTEM_ROOT$BIN_DIR"
    LAUNCHER_PLAN=install
  fi
  SUPPORT_STAGE="$(mktemp -d "$SUPPORT/.upgrade.XXXXXXXX")"
  TOKEN="${SUPPORT_STAGE##*.}"
  upgrade_paths
  if exists "$APP_STAGE" || { [[ -n "$CLI_STAGE" ]] && exists "$CLI_STAGE"; }; then
    rmdir "$SUPPORT_STAGE"
    fail "Staging path already in use. Retry installation."
  fi
  IDENTITY="$(upgrade_identity)"

  # Record the intent before creating the sibling directories. A full volume
  # or an unwritable bin directory can fail even before copying begins.
  write_journal cleanup
  trap 'trap - HUP INT TERM; recover_upgrade' EXIT
  trap 'exit 1' HUP INT TERM
  trace "action=staging transaction=$TOKEN"
  for stage in "$SUPPORT_STAGE" "$APP_STAGE" "$CLI_STAGE"; do
    [[ -n "$stage" ]] || continue
    if [[ "$stage" != "$SUPPORT_STAGE" ]]; then mkdir -m 0700 "$stage"; fi
    printf '%s\n' "$IDENTITY" > "$stage/owner"
    mkdir "$stage/new" "$stage/old"
  done
}

prepare_app() {
  local source="$SCRIPT_DIR/$APP_NAME" staged="$APP_STAGE/new/$APP_NAME" bundle_id
  if command -v ditto >/dev/null 2>&1; then
    ditto "$source" "$staged"
  else
    cp -R "$source" "$staged"
  fi
  [[ -f "$staged/Contents/MacOS/windshare" && -x "$staged/Contents/MacOS/windshare" &&
     -f "$staged/Contents/Frameworks/libwindshare_host.dylib" && -f "$staged/Contents/Info.plist" ]] || fail "Incomplete application bundle: $source"
  NEW_APP_HASH="$(bundle_digest "$staged")" || fail "Cannot fingerprint $staged."
  bundle_id="$(plutil -extract CFBundleIdentifier raw -o - "$staged/Contents/Info.plist")"
  [[ "$bundle_id" == "$BUNDLE_ID" ]] || fail "Unexpected bundle identity: $bundle_id."
  codesign --verify --deep --strict "$staged" || fail "Signature validation failed for $source."
}

quote_shell() {
  # Bash 3.2 interprets literal replacement escapes differently from newer Bash.
  local value="$1" quote="'" escaped="'\\''"
  printf "'%s'" "${value//$quote/$escaped}"
}

prepare_launcher() {
  NEW_CLI_HASH=skipped
  if [[ "$CLI_STATE" == unmanaged ]]; then return; fi
  local wrapper="$CLI_STAGE/new/$BIN_NAME" executable="$APP_PARENT/$APP_NAME/Contents/MacOS/windshare"
  {
    printf '%s\n' '#!/bin/sh' '# windshare-macos-cli-wrapper'
    printf '%s\n' 'export WINDSHARE_MACOS_CLI_LAUNCH=1'
    printf 'exec %s "$@"\n' "$(quote_shell "$executable")"
  } > "$wrapper"
  chmod 0755 "$wrapper"
  NEW_CLI_HASH="$(digest < "$wrapper")"
}

prepare_support() {
  local dir="$SUPPORT_STAGE/new" support_hash
  install -m 0755 "$SCRIPT_DIR/uninstall.sh" "$dir/uninstall.sh"
  install -m 0644 "$SCRIPT_DIR/installation.sh" "$dir/installation.sh"
  printf '%s\n' "$CHANNEL" "$VERSION" "$BUNDLE_ID" "$APP_NAME" "$BIN_NAME" "$MODE" > "$dir/install.meta"
  support_hash="$(support_digest "$dir")"
  printf '%s %s %s %s %s\n' "$BUNDLE_ID" "$MODE" "$NEW_APP_HASH" "$NEW_CLI_HASH" "$support_hash" > "$dir/receipt"
}

publish_upgrade() {
  local i stage target name snapshot
  snapshot="$(upgrade_digest prepare)" || fail "Cannot verify staged upgrade."
  write_journal rollback "$snapshot"
  trace "action=publishing transaction=$TOKEN"
  for i in "${!TARGETS[@]}"; do
    stage="${STAGES[i]}"
    target="${TARGETS[i]}"
    name="${target##*/}"
    if exists "$target"; then mv "$target" "$stage/old/$name"; fi
    mv "$stage/new/$name" "$target"
  done
  # Only switch to cleanup once the receipt and everything it covers are live.
  write_journal cleanup
  trap - EXIT HUP INT TERM
  trace "action=committed transaction=$TOKEN version=$VERSION launcher=$CLI_STATE"
  clear_upgrade
}
