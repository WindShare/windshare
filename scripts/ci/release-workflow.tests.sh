#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

fail() {
  echo "release workflow contract: $1" >&2
  exit 1
}

assert_contains() {
  local file_path="$1"
  local expected="$2"
  grep -Fq -- "$expected" "$file_path" ||
    fail "$file_path is missing: $expected"
}

assert_not_contains() {
  local file_path="$1"
  local forbidden="$2"
  if grep -Fq -- "$forbidden" "$file_path"; then
    fail "$file_path contains retired release text: $forbidden"
  fi
}

assert_precedes() {
  local file_path="$1"
  local earlier="$2"
  local later="$3"
  local earlier_line
  local later_line
  earlier_line="$(grep -Fn -- "$earlier" "$file_path" | tail -n 1 | cut -d: -f1 || true)"
  later_line="$(grep -Fn -- "$later" "$file_path" | tail -n 1 | cut -d: -f1 || true)"
  [ -n "$earlier_line" ] || fail "$file_path is missing ordered step: $earlier"
  [ -n "$later_line" ] || fail "$file_path is missing ordered step: $later"
  [ "$earlier_line" -lt "$later_line" ] ||
    fail "$file_path runs '$earlier' after '$later'"
}

assert_job_precedes() {
  local file_path="$1"
  local job_id="$2"
  local earlier="$3"
  local later="$4"
  awk -v job="$job_id" -v e="$earlier" -v l="$later" '
    $0 ~ ("^  " job ":$") { in_job = 1; next }
    in_job && /^  [A-Za-z0-9_-]+:$/ { in_job = 0 }
    in_job && index($0, e) > 0 && !e_line { e_line = NR }
    in_job && index($0, l) > 0 && !l_line { l_line = NR }
    END { exit !(e_line && l_line && e_line < l_line) }
  ' "$file_path" ||
    fail "$file_path job '\''$job_id'\'' must run '\''$earlier'\'' before '\''$later'\''"
}

workflow=.github/workflows/release.yml
official_network=.github/workflows/official-network.yml
console_bundle=.github/workflows/console-bundle.yml
native_output=.github/workflows/native-output.yml
weekly=.github/workflows/weekly.yml
ci=.github/workflows/ci.yml
linux_gate=scripts/ci/linux/release.sh
windows_gate=scripts/ci/windows/release.ps1
linux_web=scripts/ci/linux/web.sh
windows_web=scripts/ci/windows/web.ps1

assert_contains "$workflow" 'workflow_dispatch:'
assert_contains "$workflow" 'commit_sha:'
assert_contains "$workflow" 'version:'
assert_contains "$workflow" 'ref: ${{ github.event.repository.default_branch }}'
assert_contains "$workflow" 'run: bash scripts/ci/release-ref.sh resolve'
assert_contains "$workflow" 'run: bash scripts/ci/release-ref.sh publish'
[ "$(grep -Fc 'WORKFLOW_REF: ${{ github.ref }}' "$workflow")" -eq 2 ] ||
  fail "$workflow must pass WORKFLOW_REF to both resolve and publish"
assert_contains "$official_network" 'WORKFLOW_REF: ${{ github.ref }}'
assert_contains "$official_network" 'DEFAULT_BRANCH: ${{ github.event.repository.default_branch }}'
assert_precedes "$official_network" 'Verify default-branch workflow authority' \
  'Verify immutable release identity and provisioned trust'
assert_contains "$workflow" 'uses: ./.github/workflows/console-bundle.yml'
assert_contains "$workflow" 'uses: ./.github/workflows/native-output.yml'
assert_contains "$workflow" 'ref: ${{ needs.release.outputs.commit_sha }}'
assert_contains "$workflow" '- console-bundle'
assert_contains "$workflow" '- native-output'
assert_contains "$workflow" '- cli-macos-smoke'
assert_contains "$console_bundle" 'test "$(git rev-parse HEAD)" = "$EXPECTED_REF"'
assert_contains "$console_bundle" 'pnpm -C consoles run verify:dist "$APP"'
assert_contains "$native_output" 'test "$(git rev-parse HEAD)" = "$EXPECTED_REF"'
assert_contains "$linux_web" 'pnpm -C consoles verify:dist'
assert_contains "$windows_web" 'pnpm -C consoles verify:dist'
assert_contains "$workflow" 'scripts/ci/linux/release.sh "$RELEASE_VERSION" "$RELEASE_COMMIT_SHA" linux-ext4 verify'
assert_contains "$workflow" 'scripts/ci/linux/release.sh "$RELEASE_VERSION" "$RELEASE_COMMIT_SHA" "" package-cli'
assert_contains "$workflow" 'scripts/ci/linux/release.sh "$RELEASE_VERSION" "$RELEASE_COMMIT_SHA" "" package-relay'
assert_contains "$workflow" 'scripts/ci/windows/release.ps1 -Version $env:RELEASE_VERSION -CommitSHA $env:RELEASE_COMMIT_SHA -NativeProfile windows-ntfs -Mode verify'
assert_contains "$workflow" 'group: release-linux-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-windows-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-cli-binaries-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-cli-macos-smoke-${{ matrix.arch }}-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-relay-binaries-${{ matrix.arch }}-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-cloudflare-bundle-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-desktop-windows-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-desktop-linux-${{ matrix.arch }}-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-publish-${{ needs.release.outputs.version }}'
assert_contains "$workflow" 'group: release-homebrew'
assert_not_contains "$workflow" 'group: release-homebrew-${{ needs.release.outputs.version }}'
assert_contains "$workflow" '- cli-binaries'
assert_contains "$workflow" '- relay-binaries'
assert_contains "$workflow" '- cloudflare-bundle'
assert_contains "$workflow" '- desktop-windows'
assert_contains "$workflow" '- desktop-linux'
assert_job_precedes "$workflow" publish '- desktop-macos' 'pattern: release-*'
assert_contains "$workflow" 'default: notarized'
assert_contains "$workflow" 'WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: SHA256SUMS-desktop-macos-${{ matrix.arch }}'
assert_contains "$workflow" 'MACOS_DISTRIBUTION: ${{ inputs.macos_distribution }}'
assert_contains "$workflow" 'smoke-dmg.sh "$RUNNER_TEMP/release-assets" "$ARCH" "$WINDSHARE_RELEASE_VERSION" "$MACOS_DISTRIBUTION"'
assert_contains "$workflow" 'group: release-desktop-macos-${{ matrix.arch }}-${{ needs.release.outputs.version }}'
mac_archive='name: macos-app-${{ matrix.arch }}'
mac_image='name: macos-image-${{ matrix.arch }}'
mac_submit='notary-release.mjs submit "$RUNNER_TEMP/macos-app" "$RUNNER_TEMP/macos-image"'
mac_complete='notary-release.mjs complete "$RUNNER_TEMP/macos-submission" "$RUNNER_TEMP/release-assets"'
assert_job_precedes "$workflow" desktop-macos-build 'node desktop/package.mjs release' 'actions/upload-artifact@'
assert_job_precedes "$workflow" desktop-macos-build 'actions/upload-artifact@' "$mac_archive"
assert_job_precedes "$workflow" desktop-macos-image 'needs: [release, desktop-macos-build]' 'actions/download-artifact@'
assert_job_precedes "$workflow" desktop-macos-image "$mac_archive" "$mac_submit"
assert_job_precedes "$workflow" desktop-macos-image "if: inputs.macos_distribution == 'unnotarized'" 'dmg.mjs release'
assert_job_precedes "$workflow" desktop-macos-image "if: inputs.macos_distribution == 'notarized'" "$mac_submit"
assert_job_precedes "$workflow" desktop-macos-image "$mac_submit" 'actions/upload-artifact@'
assert_job_precedes "$workflow" desktop-macos-image "$mac_image" '/macos-image/submission.json'
assert_job_precedes "$workflow" desktop-macos 'needs: [release, desktop-macos-image]' 'actions/download-artifact@'
assert_job_precedes "$workflow" desktop-macos "$mac_image" "$mac_complete"
assert_job_precedes "$workflow" desktop-macos "if: inputs.macos_distribution == 'notarized'" "$mac_complete"
assert_job_precedes "$workflow" desktop-macos "$mac_complete" 'bash scripts/ci/macos/smoke-dmg.sh'
assert_job_precedes "$workflow" desktop-macos 'bash scripts/ci/macos/smoke-dmg.sh' 'actions/upload-artifact@'
assert_job_precedes "$workflow" desktop-macos 'actions/upload-artifact@' 'name: release-desktop-macos-${{ matrix.arch }}'
mac_completion="$(sed -n '/^  desktop-macos:$/,/^  [a-z].*:$/p' "$workflow")"
case "$mac_completion" in
  *MACOS_CERTIFICATE_*|*'notary-release.mjs submit'*|*'dmg.mjs release'*)
    fail 'macOS completion must never sign or resubmit the image' ;;
esac
# A profiling build replaces the Cargo executable. The distributable archive must already be sealed.
assert_job_precedes "$ci" desktop-macos 'node desktop/package.mjs debug' 'node scripts/ci/macos/stage-profiling-cli.mjs'
assert_job_precedes "$ci" desktop-macos 'node desktop/install/macos/dmg.mjs debug' 'bash scripts/ci/macos/smoke-dmg.sh'
assert_job_precedes "$ci" desktop-macos 'bash scripts/ci/macos/smoke-dmg.sh' 'bash scripts/ci/macos/verify-cli.sh'
assert_job_precedes "$workflow" publish 'stage_macos_dmgs' '> SHA256SUMS'
bash scripts/ci/macos/dmg-assets.tests.sh
assert_contains "$workflow" 'runner: macos-15'
assert_contains "$workflow" 'runner: macos-15-intel'
assert_contains "$workflow" 'runner: ubuntu-24.04-arm'
assert_contains "$workflow" 'musl_target: aarch64-unknown-linux-musl'
assert_contains "$workflow" 'test "$packaged_sha" = "$LINUX_VERIFY_SHA"'
assert_contains "$workflow" 'test "$packaged_sha" = "$WINDOWS_VERIFY_SHA"'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-darwin-arm64.tar.gz'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-darwin-amd64.tar.gz'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-linux-amd64.tar.gz'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-linux-arm64.tar.gz'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-windows-amd64.zip'
assert_contains "$workflow" 'windshare-$RELEASE_VERSION-windows-arm64.zip'
assert_contains "$workflow" 'wsrelay-$RELEASE_VERSION-linux-amd64.tar.gz'
assert_contains "$workflow" 'wsrelay-$RELEASE_VERSION-linux-arm64.tar.gz'
assert_contains "$workflow" 'windshare-cloudflare-$RELEASE_VERSION.tar.gz'
assert_contains "$workflow" 'SHA256SUMS-cloudflare'
assert_contains "$workflow" 'windshare-desktop-$RELEASE_VERSION-windows-amd64.exe'
assert_contains "$workflow" 'SHA256SUMS-desktop-windows-amd64'
assert_contains "$workflow" 'windshare-desktop-$RELEASE_VERSION-linux-amd64.deb'
assert_contains "$workflow" 'windshare-desktop-$RELEASE_VERSION-linux-amd64.tar.gz'
assert_contains "$workflow" 'windshare-desktop-$RELEASE_VERSION-linux-arm64.deb'
assert_contains "$workflow" 'windshare-desktop-$RELEASE_VERSION-linux-arm64.tar.gz'
assert_contains "$workflow" 'SHA256SUMS-desktop-linux-amd64'
assert_contains "$workflow" 'SHA256SUMS-desktop-linux-arm64'
assert_contains "$workflow" "WINDSHARE_WINDOWS_REGISTRATION_MODE = 'classic'"
assert_not_contains "$workflow" "WINDSHARE_DESKTOP_ARCHIVE"
assert_contains "$workflow" "WINDSHARE_DESKTOP_CHECKSUM_MANIFEST = 'SHA256SUMS-desktop-windows-amd64'"
assert_contains "$workflow" 'WINDSHARE_DESKTOP_CHECKSUM_MANIFEST="SHA256SUMS-desktop-linux-$LINUX_ARCH"'
assert_contains "$workflow" 'node desktop/package.mjs release rustup run stable cargo'
assert_contains "$workflow" './scripts/ci/windows/smoke-desktop-installer.ps1'
assert_job_precedes "$workflow" desktop-windows \
  'node desktop/package.mjs release rustup run stable cargo' \
  './scripts/ci/windows/smoke-desktop-installer.ps1'
assert_contains "$workflow" 'bash scripts/ci/linux/desktop/run-in-container.sh --clean-room'
assert_contains "$workflow" 'bash scripts/ci/linux/desktop/smoke-installer.sh'
assert_contains "$workflow" '--deb-images ubuntu:22.04,ubuntu:24.04,debian:12'
assert_job_precedes "$workflow" desktop-linux \
  'node desktop/package.mjs release rustup run stable cargo' \
  'bash scripts/ci/linux/desktop/smoke-installer.sh'
# Manual Sparse coverage cannot substitute for the PR checks on the uploaded Classic installer.
assert_job_precedes "$ci" desktop-windows-package \
  'WINDSHARE_WINDOWS_REGISTRATION_MODE: classic' \
  'node scripts/ci/windows/desktop/verify-development.mjs'
assert_job_precedes "$ci" desktop-windows-package \
  'node scripts/ci/windows/desktop/verify-development.mjs' \
  'WINDSHARE_INSTALL_CHANNEL: release'
assert_job_precedes "$ci" desktop-windows-package \
  'WINDSHARE_INSTALL_CHANNEL: release' \
  './scripts/ci/windows/desktop/smoke-channels.ps1'
assert_job_precedes "$ci" desktop-windows-package \
  '-DevelopmentInstaller dist/desktop/windshare-desktop-windows-amd64-debug.exe' \
  'name: windshare-desktop-windows'
assert_contains "$ci" 'linux-desktop-build-image-v1-'
assert_contains "$ci" "if: always() && steps.linux-desktop-image-cache.outcome == 'success' && steps.linux-desktop-image-cache.outputs.cache-hit != 'true'"
desktop_check='make -j2 -f scripts/ci/rust/gates.mk desktop-check'
linux_desktop_check="bash scripts/ci/linux/desktop/run-in-container.sh $desktop_check"
assert_job_precedes "$ci" desktop-windows 'setup-windows-desktop' "$desktop_check"
assert_job_precedes "$ci" desktop-macos "$desktop_check" 'node desktop/package.mjs debug'
assert_contains "$ci" 'bash scripts/ci/linux/desktop/smoke-installer.sh'
assert_contains "$ci" '--deb-images ubuntu:22.04'
assert_job_precedes "$ci" desktop-linux \
  'Save Linux desktop baseline Docker image' \
  'Remove temporary Linux desktop baseline Docker image archive'
assert_job_precedes "$ci" desktop-linux \
  'Remove temporary Linux desktop baseline Docker image archive' \
  "$linux_desktop_check"
assert_job_precedes "$ci" desktop-linux \
  "$linux_desktop_check" \
  'bash scripts/ci/linux/desktop/smoke-installer.sh'
assert_contains "$workflow" 'run: worker-build --release --locked'
assert_not_contains "$workflow" 'shared-key: relay-cloudflare-wasm'
assert_contains "$workflow" 'scripts/deploy/cloudflare/release/package.mjs package'
assert_contains "$workflow" 'scripts/deploy/cloudflare/release/package.mjs verify'
assert_contains "$workflow" 'npm --prefix "$extracted/relay-rust/crates/relay-cloudflare" ci'
assert_contains "$workflow" 'node scripts/deploy/cloudflare/release/package.mjs smoke --dir "$extracted"'
assert_contains "$workflow" 'node --test relay-rust/crates/relay-cloudflare/tests/access.test.mjs'
assert_precedes "$workflow" 'run: worker-build --release --locked' \
  'scripts/deploy/cloudflare/release/package.mjs package'
assert_precedes "$workflow" 'scripts/deploy/cloudflare/release/package.mjs package' \
  'node --test relay-rust/crates/relay-cloudflare/tests/access.test.mjs'
assert_contains .github/workflows/cloudflare-relay-verify.yml 'skip_bundle_smoke:'
assert_contains .github/workflows/cloudflare-relay-verify.yml 'scripts/deploy/cloudflare/release/package.mjs package'
assert_contains .github/workflows/cloudflare-relay-verify.yml 'npm --prefix "$extracted/relay-rust/crates/relay-cloudflare" ci'
assert_contains .github/workflows/cloudflare-relay-verify.yml 'node scripts/deploy/cloudflare/release/package.mjs smoke --dir "$extracted"'
awk '
  /^[[:space:]]+- name: Smoke-test prebuilt Cloudflare bundle packaging$/ { in_step = 1; next }
  in_step && /^[[:space:]]+- / { in_step = 0 }
  in_step && /if: inputs\.skip_bundle_smoke != true/ { saw_guard = 1 }
  END { exit !saw_guard }
' .github/workflows/cloudflare-relay-verify.yml ||
  fail ".github/workflows/cloudflare-relay-verify.yml bundle smoke step must check inputs.skip_bundle_smoke != true"
assert_contains "$ci" 'workflow_dispatch:'
cloudflare_relay=.github/workflows/cloudflare-relay.yml
cloudflare_relay_main=.github/workflows/cloudflare-relay-main.yml

assert_relay_deploy_gate() {
  local file="$1" job="$2" channel="$3"
  # A job-level queue lets an older source build finish verification after a manual rollback.
  awk -v job="$job" -v channel="vars.CLOUDFLARE_AUTO_DEPLOY == '$channel'" '
    /^concurrency:$/ { block = "queue"; next }
    /^jobs:$/ { block = ""; next }
    $0 == "  " job ":" { in_job = 1; next }
    in_job && /^    if:/ { block = "guard"; next }
    block == "guard" && /^    [^ ]/ { exit }
    block { expr[block] = expr[block] " " $0 }
    block == "queue" && /^  queue: max$/ { queued = 1 }
    END {
      if (!queued || expr["queue"] !~ /cloudflare-relay/ || expr["queue"] !~ /github.run_id/) exit 1
      for (i in expr) {
        if (!index(expr[i], channel) || !index(expr[i], "workflow_dispatch") ||
            !index(expr[i], "!github.event.deleted") || !index(expr[i], "github.event.repository.default_branch")) exit 1
      }
      if (!expr["guard"]) exit 1
    }
  ' "$file" || fail "$file must queue eligible $channel deployments before verification and isolate skipped runs"
  assert_not_contains "$file" 'cancel-in-progress: true'
}

assert_contains "$cloudflare_relay" 'name: Deploy private relay'
assert_contains "$cloudflare_relay_main" 'name: Deploy private relay (main source)'
assert_relay_deploy_gate "$cloudflare_relay" deploy-release release
assert_relay_deploy_gate "$cloudflare_relay_main" preflight-main source
for cf_deploy_workflow in "$cloudflare_relay" "$cloudflare_relay_main"; do
  assert_contains "$cf_deploy_workflow" 'workflow_dispatch:'
  assert_contains "$cf_deploy_workflow" 'push:'
  assert_contains "$cf_deploy_workflow" 'branches: [main]'
  assert_not_contains "$cf_deploy_workflow" 'inputs.source'
  assert_contains "$cf_deploy_workflow" 'DEFAULT_BRANCH: ${{ github.event.repository.default_branch }}'
  assert_contains "$cf_deploy_workflow" 'WORKFLOW_REF: ${{ github.ref }}'
  awk '
    /^[[:space:]]+- name: Verify default-branch workflow authority$/ && !verify_line { verify_line = NR }
    /^[[:space:]]+- uses: actions\/checkout@v7$/ && !checkout_line { checkout_line = NR }
    END { exit !(verify_line && checkout_line && verify_line < checkout_line) }
  ' "$cf_deploy_workflow" ||
    fail "$cf_deploy_workflow must verify default-branch workflow authority before the first checkout"
done
assert_not_contains "$cloudflare_relay" 'paths:'
assert_not_contains "$cloudflare_relay" 'paths-ignore:'
[ "$(grep -Fc 'INPUT_VERSION: ${{ inputs.version }}' "$cloudflare_relay")" -eq 1 ] ||
  fail "$cloudflare_relay must pass INPUT_VERSION only to fetch"
assert_contains "$cloudflare_relay" 'node "$BUNDLE_DIR/scripts/deploy/cloudflare/run.mjs" --validate'
assert_not_contains "$cloudflare_relay" 'node scripts/deploy/cloudflare/run.mjs --validate'
assert_precedes "$cloudflare_relay" \
  'scripts/deploy/cloudflare/release/fetch.mjs fetch' \
  'node "$BUNDLE_DIR/scripts/deploy/cloudflare/run.mjs" --validate'
assert_precedes "$cloudflare_relay" \
  'node "$BUNDLE_DIR/scripts/deploy/cloudflare/run.mjs" --validate' \
  'npm --prefix "$BUNDLE_DIR/relay-rust/crates/relay-cloudflare" ci'
assert_contains "$cloudflare_relay_main" 'node scripts/deploy/cloudflare/run.mjs --validate'
assert_not_contains "$cloudflare_relay" 'preflight-main'
assert_not_contains "$cloudflare_relay" 'deploy-main'
awk '
  /^[[:space:]]+- id: fetch$/ { seen_fetch = 1; in_fetch = 1; next }
  in_fetch && /^[[:space:]]+- / { in_fetch = 0 }
  in_fetch && /secrets\./ { found_secret = 1 }
  END { exit !(seen_fetch && !found_secret) }
' "$cloudflare_relay" ||
  fail "$cloudflare_relay fetch step must exist and must not receive repository secrets"
assert_not_contains "$cloudflare_relay" 'attestations: read'
assert_contains "$cloudflare_relay" 'steps.fetch.outputs.lock_sha256'
assert_contains "$cloudflare_relay" 'WINDSHARE_BUNDLE_SHA256: ${{ steps.fetch.outputs.bundle_sha256 }}'
assert_precedes "$cloudflare_relay" 'node scripts/deploy/cloudflare/queue.mjs' 'scripts/deploy/cloudflare/release/fetch.mjs fetch'
assert_precedes "$cloudflare_relay_main" 'node scripts/deploy/cloudflare/queue.mjs' 'node scripts/deploy/cloudflare/run.mjs --validate'
assert_contains "$cloudflare_relay" 'npm --prefix "$BUNDLE_DIR/relay-rust/crates/relay-cloudflare" ci'
assert_contains "$cloudflare_relay" 'node "$BUNDLE_DIR/scripts/deploy/cloudflare/run.mjs"'

assert_contains "$cloudflare_relay_main" '.github/workflows/cloudflare-relay-main.yml'
assert_contains "$cloudflare_relay_main" "'!scripts/deploy/cloudflare/release/**'"
assert_contains "$cloudflare_relay_main" "'!scripts/deploy/cloudflare/smoke.mjs'"
assert_contains "$cloudflare_relay_main" 'needs: preflight-main'
assert_contains "$cloudflare_relay_main" 'needs: [preflight-main, verify]'
assert_contains "$cloudflare_relay_main" 'caller_managed: true'
assert_contains "$cloudflare_relay_main" 'skip_bundle_smoke: true'
assert_not_contains "$cloudflare_relay_main" 'inputs.version'
assert_not_contains "$cloudflare_relay_main" 'attestations: read'
assert_not_contains "$cloudflare_relay_main" 'deploy-release'
for cf_test_runner in \
  "$workflow" \
  .github/workflows/cloudflare-relay-verify.yml \
  "$cloudflare_relay_main" \
  scripts/ci/linux/hygiene.sh \
  scripts/ci/windows/hygiene.ps1; do
  assert_contains "$cf_test_runner" "node --test 'scripts/deploy/cloudflare/**/*.test.mjs'"
done
assert_contains "$workflow" 'windshare-desktop-${{ needs.release.outputs.version }}-*.exe'
assert_contains "$workflow" 'windshare-desktop-${{ needs.release.outputs.version }}-*.deb'
assert_contains "$workflow" 'windshare-desktop-${{ needs.release.outputs.version }}-*.dmg'
assert_contains "$workflow" 'windshare-desktop-${{ needs.release.outputs.version }}-*.tar.gz'
assert_contains "$workflow" 'windshare-cloudflare-${{ needs.release.outputs.version }}.tar.gz'
assert_contains "$workflow" '"$PUBLISH_ROOT/SHA256SUMS"'
assert_contains "$workflow" 'id: attest'
assert_contains "$workflow" 'actions/attest-build-provenance@v4'
assert_contains "$workflow" 'ATTESTATION_BUNDLE_PATH: ${{ steps.attest.outputs.bundle-path }}'
assert_contains "$workflow" 'windshare-release-$RELEASE_VERSION.attestation.json'
assert_contains "$workflow" 'assets+=("$attestation_asset")'
assert_precedes "$workflow" 'actions/attest-build-provenance@v4' 'Stage release provenance attestation asset'
assert_precedes "$workflow" 'Stage release provenance attestation asset' 'bash scripts/ci/release-ref.sh publish'
assert_precedes "$workflow" 'Stage release provenance attestation asset' 'gh release create "$RELEASE_VERSION" --verify-tag'
assert_contains "$workflow" './scripts/ci/_homebrewformula'
assert_contains "$workflow" 'HOMEBREW_TAP_REPO'
assert_contains "$official_network" 'WIND_OFFICIAL_DOWNLOADS: "true"'
assert_contains "$official_network" 'WINDSHARE_RELEASE_VERSION: ${{ inputs.version }}'
[ "$(grep -Fc 'WIND_BUILD_REVISION: ${{ inputs.commit_sha }}' "$official_network")" -eq 2 ] ||
  fail "$official_network must pass WIND_BUILD_REVISION to both build and cloudflare jobs"
assert_contains "$official_network" 'test -f web/dist/get-wind.sh'
assert_contains "$official_network" 'test ! -e web/dist/downloads'
assert_contains "$official_network" 'node scripts/deploy/cloudflare/release/downloads.mjs'
assert_contains "$official_network" 'cloudflare-downloads/manifest.json'
assert_not_contains "$official_network" 'WIND_RELEASE_DOWNLOADS_DIR'
assert_not_contains "$official_network" 'official/downloads/latest'
assert_contains "$official_network" 'trap cleanup_remote EXIT'
assert_contains "$official_network" 'remote_stage_template="/tmp/windshare-web.XXXXXXXX"'
assert_contains "$official_network" 'mktemp -d '\''$remote_stage_template'\'''
assert_contains "$official_network" 'rm -rf -- '\''$remote_dir'\'''
assert_not_contains "$official_network" '/tmp/windshare-web-$GITHUB_RUN_ID'
assert_contains "$official_network" '-o "ConnectTimeout=$ssh_connect_timeout_secs"'
assert_contains "$official_network" '-o "ServerAliveInterval=$ssh_alive_interval_secs"'
assert_contains "$official_network" '-o "ServerAliveCountMax=$ssh_alive_count_max"'
assert_contains "$official_network" 'if scp "${ssh_opts[@]}" official-web.tar.gz "$NODE_USER@$NODE_HOST:$candidate"; then'
assert_contains "$official_network" 'ssh "${ssh_opts[@]}" "$NODE_USER@$NODE_HOST" \'
assert_contains "$official_network" '"sudo /usr/local/sbin/windshare-install-web '\''$RELEASE_SHA'\'' '\''$digest'\'' < '\''$remote'\''"'
assert_precedes "$official_network" 'Install the verified frontend artifact' \
  'Verify mainland frontend ingress'
assert_contains "$official_network" 'probe "/get-wind.sh" "text/plain"'
assert_contains "$official_network" 'probe "/downloads/latest" "text/plain"'
assert_contains "$official_network" 'probe "/downloads/manifest.json" "application/json"'
assert_contains "$official_network" 'probe "/downloads/${mirrored_version}/SHA256SUMS" ""'
assert_contains "$official_network" 'probe "/.well-known/windshare-network" "application/json"'
assert_contains "$official_network" 'sudo /usr/local/sbin/windshare-install-downloads install %s <stage_dir> <sums_sha256>'
assert_not_contains "$official_network" 'sync-downloads'
assert_contains "$linux_gate" 'package|package-relay)'
assert_contains "$weekly" 'release.ps1 -Version v0.0.0 -CommitSHA $env:GITHUB_SHA -NativeProfile windows-ntfs -Mode verify'
[ "$(grep -Ec '^[[:space:]]+contents:[[:space:]]+write[[:space:]]*$' "$workflow")" -eq 1 ] ||
  fail "exactly one release job must receive contents: write"

for retired in 'core-candidate/' 'refs/tags/core/' 'core/v*'; do
  assert_not_contains "$workflow" "$retired"
  assert_not_contains scripts/ci/release-ref.sh "$retired"
done
assert_contains scripts/ci/release-ref.sh 'git merge-base --is-ancestor'
assert_contains scripts/ci/release-ref.sh 'release_ref_prefix=refs/tags/'
assert_contains scripts/ci/_sourcebundle/main.go 'modulePath = "github.com/windshare/windshare"'
assert_contains scripts/ci/_sourcebundle/archive.go 'No module-aware archive filter'
assert_contains scripts/ci/_sourcebundle/main_test.go 'third_party/pion/sctp/LICENSE'
assert_contains "$workflow" 'gh release create "$RELEASE_VERSION" --verify-tag'
assert_contains "$workflow" 'cmp "$ASSET_ROOT/release-cli/windshare-$RELEASE_VERSION-source.zip"'
assert_contains "$workflow" 'if-no-files-found: error'

assert_contains "$workflow" 'uses: ./.github/actions/setup-govulncheck'
assert_not_contains "$workflow" 'go install golang.org/x/vuln/cmd/govulncheck@latest'
assert_contains "$workflow" 'uses: Swatinem/rust-cache@v2'
assert_contains "$workflow" 'CARGO_TARGET_DIR:'
assert_contains "$weekly" 'uses: ./.github/actions/setup-govulncheck'
assert_not_contains "$weekly" 'go install golang.org/x/vuln/cmd/govulncheck@latest'
assert_contains "$weekly" 'CARGO_TARGET_DIR:'

for release_gate in "$linux_gate" "$windows_gate"; do
  assert_contains "$release_gate" 'mod tidy -diff'
  assert_contains "$release_gate" 'mod verify'
  assert_contains "$release_gate" './scripts/ci/_coreboundary'
  assert_contains "$release_gate" 'build ./...'
  assert_contains "$release_gate" 'test'
  assert_contains "$release_gate" './scripts/ci/_piondeps'
  assert_contains "$release_gate" './scripts/ci/_releaseassets'
done
assert_contains "$linux_gate" './scripts/ci/_piondeps -reproduce'

assert_contains "$linux_gate" '"$install_root/wind" --help'
assert_contains "$linux_gate" '"$install_root/wind" --version'
assert_not_contains "$linux_gate" '"$install_root/windshare"'
assert_contains "$windows_gate" "Join-Path \$cliInstallRoot 'wind.exe'"
assert_contains "$windows_gate" "& (Join-Path \$cliInstallRoot 'wind.exe') --version"
assert_not_contains "$windows_gate" "Join-Path \$cliInstallRoot 'windshare.exe'"
assert_contains "$workflow" 'expected_version="wind $RELEASE_VERSION ($RELEASE_COMMIT_SHA)"'

# Tests may execute arbitrary repository code, so exact-artifact consumers must
# finish first and the Linux certifier itself must come from the proven checkout.
assert_contains "$linux_gate" 'bash "$release_repository/scripts/ci/native-output/linux/certify.sh"'
assert_not_contains "$linux_gate" 'bash scripts/ci/native-output/linux/certify.sh'
assert_precedes "$linux_gate" 'bash scripts/install/install.sh "$install_root"' \
  'go test -count=1 -timeout="$module_suite_test_timeout" ./...'
assert_precedes "$linux_gate" 'bash "$release_repository/scripts/ci/native-output/linux/certify.sh"' \
  'go test -count=1 -timeout="$module_suite_test_timeout" ./...'
assert_precedes "$windows_gate" './scripts/install/windows/install.ps1 -Destination $cliInstallRoot' \
  'Invoke-ExtractedWindowsModuleTests'
assert_precedes "$windows_gate" 'Invoke-RequiredWindowsNativeTestsAsStandardUser' \
  'Invoke-ExtractedWindowsModuleTests'

assert_contains "$weekly" 'scripts/ci/linux/release.sh'
assert_contains "$weekly" 'scripts/ci/windows/release.ps1'
assert_not_contains "$ci" 'root-release-graph'
assert_not_contains Makefile 'root-release-graph'
assert_not_contains Makefile 'core-release'

retired_paths=(
  .github/workflows/core-release.yml
  scripts/ci/linux/root-release-graph.sh
  scripts/ci/windows/root-release-graph.ps1
  scripts/ci/core-release-ref.sh
  scripts/ci/_coremodulezip/main.go
  scripts/ci/release-archive.tests.ps1
  scripts/ci/release-archive.tests.sh
)
for retired_path in "${retired_paths[@]}"; do
  [ ! -e "$retired_path" ] || fail "retired release path still exists: $retired_path"
done

echo "release workflow tests: PASS"
