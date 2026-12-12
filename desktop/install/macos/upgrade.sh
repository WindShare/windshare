#!/usr/bin/env bash
# Each component is staged beside its destination, even if Applications and
# the user's home are on different volumes. Keep the old files until the
# receipt is published so ordinary failures and handled signals can roll back.

begin_upgrade() {
  APP_STAGE=""
  CLI_STAGE=""
  SUPPORT_STAGE=""
  CHANGE_COUNT=0
  COMMITTED=0
  trap 'finish_upgrade; unlock_installation' EXIT
  trap 'exit 1' HUP INT TERM
  APP_STAGE="$(mktemp -d "$SYSTEM_ROOT$APP_PARENT/.windshare.XXXXXXXX")"
  SUPPORT_STAGE="$(mktemp -d "$SUPPORT/.upgrade.XXXXXXXX")"
  mkdir "$APP_STAGE/new" "$APP_STAGE/old" "$SUPPORT_STAGE/new" "$SUPPORT_STAGE/old"
  if [[ "$CLI_STATE" != unmanaged ]]; then
    mkdir -p "$SYSTEM_ROOT$BIN_DIR"
    CLI_STAGE="$(mktemp -d "$SYSTEM_ROOT$BIN_DIR/.windshare.XXXXXXXX")"
    mkdir "$CLI_STAGE/new" "$CLI_STAGE/old"
  fi
}

publish() {
  local stage="$1" target="$2" name="${2##*/}"
  STAGES[CHANGE_COUNT]="$stage"
  TARGETS[CHANGE_COUNT]="$target"
  CHANGE_COUNT=$((CHANGE_COUNT + 1))
  if exists "$target"; then mv "$target" "$stage/old/$name"; fi
  mv "$stage/new/$name" "$target"
}

finish_upgrade() {
  local i stage target name failed=0
  trap - HUP INT TERM
  if [[ "$COMMITTED" == 0 ]]; then
    trace "action=rollback changes=$CHANGE_COUNT"
    for ((i=CHANGE_COUNT-1; i>=0; i--)); do
      stage="${STAGES[i]}"
      target="${TARGETS[i]}"
      name="${target##*/}"
      if ! exists "$stage/new/$name" && exists "$target"; then
        mv "$target" "$stage/new/$name" || { failed=1; continue; }
      fi
      if exists "$stage/old/$name"; then
        mv "$stage/old/$name" "$target" || failed=1
      fi
    done
  fi
  if [[ "$failed" == 1 ]]; then
    echo "Rollback incomplete. Backups retained in: $APP_STAGE $CLI_STAGE $SUPPORT_STAGE" >&2
    return
  fi
  for stage in "$APP_STAGE" "$CLI_STAGE" "$SUPPORT_STAGE"; do
    if [[ -n "$stage" ]]; then rm -rf -- "$stage"; fi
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
  local file
  publish "$APP_STAGE" "$APP"
  if [[ "$NEW_CLI_HASH" != skipped ]]; then publish "$CLI_STAGE" "$CLI"; fi
  for file in "${SUPPORT_FILES[@]}" receipt; do
    publish "$SUPPORT_STAGE" "$SUPPORT/$file"
  done
  COMMITTED=1
  trace "action=committed version=$VERSION launcher=$CLI_STATE"
}
