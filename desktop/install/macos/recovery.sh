#!/usr/bin/env bash
# The archive installer is the recovery entry point. The installed uninstaller
# and its metadata can themselves be between renames after an interruption.

upgrade_paths() {
  local file
  APP_STAGE="$SYSTEM_ROOT$APP_PARENT/.windshare.$TOKEN"
  SUPPORT_STAGE="$SUPPORT/.upgrade.$TOKEN"
  CLI_STAGE=""
  STAGES=("$APP_STAGE")
  TARGETS=("$APP")
  if [[ "$LAUNCHER_PLAN" == install ]]; then
    CLI_STAGE="$SYSTEM_ROOT$BIN_DIR/.windshare.$TOKEN"
    STAGES+=("$CLI_STAGE")
    TARGETS+=("$CLI")
  fi
  for file in "${SUPPORT_FILES[@]}" receipt; do
    STAGES+=("$SUPPORT_STAGE")
    TARGETS+=("$SUPPORT/$file")
  done
}

# Rebuild paths from the current scope and a random suffix. The journal
# binds that layout without supplying executable input or destination paths.
upgrade_identity() {
  printf '%s\0' "$BUNDLE_ID" "$MODE" "$TOKEN" "$CLI_STAGE" "${TARGETS[@]}" | digest
}

write_journal() {
  # A previous writer may have died before the atomic journal rename.
  if exists "$SUPPORT_STAGE/next"; then
    regular "$SUPPORT_STAGE/next" || return 1
    rm "$SUPPORT_STAGE/next" || return 1
  fi
  printf '%s %s %s %s %s\n' "$TOKEN" "$LAUNCHER_PLAN" "$IDENTITY" "$1" "${2:--}" > "$SUPPORT_STAGE/next" || return 1
  mv "$SUPPORT_STAGE/next" "$JOURNAL"
}

# Each rename preserves the contents of the two versions. Reconstruct their
# logical order even halfway through a rollback, then compare with the digest
# captured before the first move. Any third version must be left alone.
upgrade_inputs() (
  local i path stage target old new hash
  local files=()
  for i in "${!TARGETS[@]}"; do
    target="${TARGETS[i]}"
    stage="${STAGES[i]}"
    old="$stage/old/${target##*/}"
    new="$stage/new/${target##*/}"
    if ! exists "$new"; then
      new="$target"
    elif ! exists "$old"; then
      old="$target"
    elif exists "$target"; then
      return 1
    fi
    exists "$new" || return 1
    for path in "$old" "$new"; do
      if ! exists "$path"; then
        printf 'absent\n'
      elif [[ "$target" == "$APP" ]]; then
        # The normal path has just verified both bundles. Only a recovery
        # needs to read them again.
        if [[ "$1" == prepare ]]; then
          if [[ "$path" == "$new" ]]; then hash="$NEW_APP_HASH"; else hash="$APP_HASH"; fi
        else
          hash="$(bundle_digest "$path")" || return 1
        fi
        printf '%s\n' "$hash"
      else
        regular "$path" || return 1
        printf 'file\n'
        files+=("$path")
      fi
    done
  done
  "${SHA256[@]}" "${files[@]}" | cut -d ' ' -f 1
)

upgrade_digest() { upgrade_inputs "$1" | digest; }

rollback_upgrade() {
  local i stage target name
  for ((i=${#TARGETS[@]}-1; i>=0; i--)); do
    stage="${STAGES[i]}"
    target="${TARGETS[i]}"
    name="${target##*/}"
    if ! exists "$stage/new/$name"; then
      mv "$target" "$stage/new/$name" || return 1
    fi
    if exists "$stage/old/$name"; then
      mv "$stage/old/$name" "$target" || return 1
    fi
  done
  write_journal cleanup
}

recovery_failed() {
  fail "Cannot safely recover upgrade at $JOURNAL. Inspect the destinations and retained backups before retrying: $APP_STAGE $CLI_STAGE $SUPPORT_STAGE"
}

read_journal() {
  local extra
  regular "$JOURNAL" || return 1
  {
    read -r TOKEN LAUNCHER_PLAN IDENTITY RECOVERY_ACTION SNAPSHOT extra &&
      [[ -z "$extra" ]] && ! read -r extra
  } < "$JOURNAL" || return 1
  [[ -z "$extra" && "$TOKEN" =~ ^[a-zA-Z0-9]{8}$ && "$LAUNCHER_PLAN" =~ ^(install|skip)$ &&
     ( "$RECOVERY_ACTION" == cleanup && "$SNAPSHOT" == - ||
       "$RECOVERY_ACTION" == rollback && "$SNAPSHOT" =~ ^[a-f0-9]{64}$ ) ]]
}

verify_stage() {
  local stage="$1" action="$2"
  [[ -d "$stage" && ! -L "$stage" && ! -L "$stage/new" && ! -L "$stage/old" ]] || return 1
  if [[ "$action" == rollback ]]; then
    [[ -d "$stage/new" && -d "$stage/old" ]] || return 1
  elif ! exists "$stage/owner"; then
    # The last rmdir may have been interrupted. Never recurse without an owner.
    ! exists "$stage/new" && ! exists "$stage/old"
    return
  fi
  regular "$stage/owner" && [[ "$(<"$stage/owner")" == "$IDENTITY" ]]
}

recover_upgrade() {
  local stage actual
  if ! exists "$JOURNAL"; then return; fi
  read_journal || fail "Invalid upgrade record at $JOURNAL. Preserve it and inspect the installation."
  upgrade_paths
  [[ "$IDENTITY" == "$(upgrade_identity)" ]] || fail "Upgrade record does not match this installation: $JOURNAL"
  trace "action=recover transaction=$TOKEN recovery=$RECOVERY_ACTION"
  if [[ "$RECOVERY_ACTION" == rollback ]]; then
    for stage in "$APP_STAGE" "$CLI_STAGE" "$SUPPORT_STAGE"; do
      [[ -n "$stage" ]] || continue
      verify_stage "$stage" rollback || recovery_failed
    done
    actual="$(upgrade_digest recover)" || recovery_failed
    [[ "$actual" == "$SNAPSHOT" ]] || recovery_failed
    rollback_upgrade || recovery_failed
  fi
  clear_upgrade
}

clear_upgrade() {
  local stage
  for stage in "$APP_STAGE" "$CLI_STAGE" "$SUPPORT_STAGE"; do
    [[ -n "$stage" ]] && exists "$stage" || continue
    verify_stage "$stage" cleanup || recovery_failed
    if exists "$stage/owner"; then
      rm -rf -- "$stage/new" "$stage/old" || recovery_failed
      rm -f -- "$stage/next" "$stage/owner" || recovery_failed
    fi
    rmdir "$stage" || recovery_failed
  done
  rm -f -- "$JOURNAL"
}
