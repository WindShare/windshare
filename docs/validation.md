# Validation

Validation uses four entry points: local `make` gates, ordinary CI, weekly suites, and manual releases. Short Go tests need only Go; Go E2E, `integration/relayv2`, and browser product suites build `relay-native` (plus `wind` for browser suites) with stable Rust.

## Local gates

Run `make <target>` from repo root (`GOWORK=off`, `GOTOOLCHAIN=local`). Match CI tool versions in [setup-go](../.github/actions/setup-go/action.yml) and [ci.yml](../.github/workflows/ci.yml). Platform targets run `scripts/ci/{linux,windows}/<target>.{sh,ps1}`.

| Target | Runs |
|---|---|
| `check` | `rust`, `desktop-check`, Go short tests, Web/Consoles typecheck, Consoles lint/`verify:dist`, Web tests. |
| `ci`, `ci-parallel` | Ordinary gates serially or in 3 lanes: runtime (`short-go vectors rust desktop-check e2e hygiene workflow-lint sloc`), web (`web browser`), static (`gopls lint vet`). |
| `ci-full` | `ci`, `long-go`, and weekly browser supplement (no standalone Worker checks). |
| `short-go` | Pinned SCTP + core/non-core short `-race` and coverage. |
| `race`, `coverage` | Standalone short `-race` or coverage (`-count=1`). |
| `vectors`, `vectors-update` | Verify or regenerate protocol, authority, signaling, and diagnostics vectors. |
| `rust` | `relay-rust/` fmt, Clippy (`-D warnings`, native + Wasm), coverage, doctests, Wasm builds. |
| `desktop-check` | `desktop/` fmt, Clippy, Rust + installer tests, native build (Node, Go, C, GPUI deps). |
| `web` | Web/Consoles ESLint, Consoles typecheck/tests/`verify:dist`, Web build, Vitest. |
| `e2e` | Critical CLI process test (`TestUserTraceCriticalSenderRelayReceiver`). |
| `browser`, `browser-weekly` | Chromium smoke/contracts; `-weekly` adds Firefox/WebKit, progressive catalog, direct/TURN, Pion interop. |
| `long-go` | Long E2E, `integration/{relayv2,v2peer}`, catalog, and output-runtime suites. |
| `hygiene` | `gofmt`, whitespace, `go mod tidy`, script tests, Pion/Unicode checks, boundaries, package ownership. |
| `workflow-lint`, `lint`, `vet`, `sloc` | `actionlint`, `golangci-lint`, `go vet`, `sloc-guard`. |
| `gopls` | `gopls` hints (`scripts/ci/gopls/profiles.json`). |

## Ownership and boundaries

- **Go** (`go.mod`, `ignore ./desktop`): `./core/...` = core, rest = non-core. `hygiene` enforces production boundaries: `core/**` -> non-core or concrete network/transport (test-delta still blocks them except `osfs/**` and native test capabilities), `transport/**` -> `connectivity/**`, `cmd/**`/`host/**` -> `connectivity/**`/`transport/**`/`relay/**`, `engine/**` -> `osfs/**`/`adapters/**`, public (non-`internal`) `engine/**` exported APIs -> non-`core`/`engine` repo types, and `engine/**` + production hosts (`host/**`, `cmd/wind/**`, `cmd/windshare-host/**`) -> `internal/test*`. Coverage: `.testcoverage.yml`, `core/.testcoverage.yml`. Evidence modules (`internal/perfevidence`, `spikes/webrtc`, `testdata/...`) sit outside production.
- **Web** (`make web`, `web/src/` only): Blocks `application/**` and reusable modules -> `ui/**`/React, pure contracts/security -> runtime/`diagnostics`/`application`/`ui`, `diagnostics/**` <-> domain/runtime, `session/**` -> connectivity/transport/storage, and `transfer/**` -> `output/**`/`application`/`ui`; outside `application/**` and `diagnostics/**`, `ui/**` reaches `output/**`/`network/**` only via `output/model/**` and `network/contracts/**`.
- **Rust**: `relay-rust/` builds in `.target/` (`rustup run stable`, `--locked`; native tests need Go for `_goclient`; Wasm builds `relay-core`, `relay-cloudflare`, `network-authority`, `pairing-worker`). `desktop/` uses `make desktop-check`.

## Ordinary GitHub CI

[CI](../.github/workflows/ci.yml) runs on PRs, manual dispatches, and `main` pushes in `WindShare/windshare` (forks opt in via `WINDSHARE_CI_ENABLED=true`), cancelling older runs per ref. It runs the ordinary gate set on Linux, plus:

- **Cross-OS runtime**: Windows Go short tests and `relay-native` tests; Linux ext4 output fixture; reusable [native-output.yml](../.github/workflows/native-output.yml) (FAT/exFAT remounts, macOS arm64/amd64 APFS + SIGKILL recovery, manual `macos_fat32`).
- **Desktop packaging**: Linux Ubuntu 22.04 `.deb`/`.tar.gz` install smoke; Windows bootstrap, Inno Setup recovery, Classic packaging (manual Sparse); macOS signed archive, DMG, `--host-check`, and CLI handoff.

### Cloudflare and workflow checks

[Private relay verification](../.github/workflows/cloudflare-relay-verify.yml) checks consoles, deploy scripts, bundle dry-run smoke, and Miniflare access/managed-TURN contracts. [Deploy private relay](../.github/workflows/cloudflare-relay.yml) (`CLOUDFLARE_AUTO_DEPLOY=release`) and [main source](../.github/workflows/cloudflare-relay-main.yml) (`source`) share the `cloudflare-relay` queue; see [Cloudflare deployment](deploy/cloudflare-relay.md).

Opt-in local commands (outside `make ci-full` so core gates need no `worker-build`/Wrangler):

- **Workflow tests**: `npm --prefix scripts/ci/workflows ci --ignore-scripts && node --test scripts/ci/workflows/*.test.mjs`
- **Local Workers** (`relay-rust/crates/relay-cloudflare`, after `npm ci`): `npm run test:access`, `npm run test:managed-turn:browser`
- **Official pickup** requires Chromium and `npm ci` in both Worker crates (`relay-cloudflare`, `pairing-worker`). In `pairing-worker`, run `npm run test:browser` for local Workers or append `-- --live --soak` for a disposable Cloudflare pairing Worker and a 30-minute wait. Both use local primary and backup pages, a temporary Authority account and a native relay.
- **Deployed ingress** — `node scripts/deploy/network/verify-pairing.mjs` checks WebSocket upgrades at the release endpoint from both browser origins and a native sender without opening a code.
- **Live deployment smoke** requires `wasm32-unknown-unknown`, `worker-build`, Playwright Chromium, `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID`. Run `node scripts/deploy/cloudflare/smoke.mjs` for CLI-to-browser pickup, credentials, managed TURN, mode upgrades and STOP receipts on disposable Workers.
- **Pickup recovery** uses the same command with `--pickup-only` or `--pickup-soak` (30 minutes before first reusable pickup). Both use an isolated test entrypoint to reset and pause pairing, verify two independent downloads and compare ordinary links. Reported SQLite row changes exclude probe writes and do not estimate billing.

### Manual macOS checks

- **Tarball**: run `windshare --live-share <file>`, start a download, close Terminal; verify completion, live link, and Finder handoff to the same instance.
- **DMG** (Apple Silicon + Intel, after install/signing changes): verify checksum on a clean Mac, drag to Applications, launch (notarized or per [first launch](installation.md#macos-desktop-macos-13)), test download + Finder/Dock/`open -a WindShare`, and verify upgrade + Trash/reinstall preserve preferences and SuperShare expiry.

## Weekly CI

[Weekly Product Stability](../.github/workflows/weekly.yml) runs Sundays 04:23 UTC (`WindShare/windshare` or `WINDSHARE_CI_ENABLED=true`) and manually: Linux/Windows `integration/...`, durable output, native-output release checks, long Go E2E/catalog (`^TestLong`), relay container probe, progressive catalog, direct/TURN, local-Worker pickup & managed-TURN, Pion interop, Firefox/WebKit suites, and Windows browser smoke.

## Release workflow

[Source and Binary Release](../.github/workflows/release.yml) runs manually from the default branch with `commit_sha`, `version` (`vX.Y.Z`), and `macos_distribution` (`notarized` default, or `unnotarized`). Both commits must be on the default branch; retries reuse workflow-commit helpers, and candidates must match [`scripts/ci/_releaseassets/layout`](../scripts/ci/_releaseassets/layout).

- **Verification**: Deterministic source bundles (with pinned Pion) run Linux (ext4) and Windows (NTFS) build/vet/`govulncheck`/tests/native-output gates, plus [native-output.yml](../.github/workflows/native-output.yml) and `console-dist/`.
- **Packaging** (clean checkouts): `windshare-cli` (+ macOS smoke), static-musl Linux `wsrelay` (+ restart probe), `windshare-cloudflare-vX.Y.Z.tar.gz` (dry-run + access checks), and Windows/Linux/macOS desktop installers.
- **Publication**: Matches source-bundle digests, emits `SHA256SUMS` + Sigstore attestation (`windshare-release-vX.Y.Z.attestation.json`), tags immutably, publishes artifacts, and optionally updates `homebrew-tap` (`HOMEBREW_TAP_REPO`/`HOMEBREW_TAP_TOKEN`) and `official-network` (`OFFICIAL_NETWORK_ENABLED=true`).
- **macOS signing & recovery**: `notarized` needs `MACOS_CERTIFICATE_P12_BASE64`, `MACOS_CERTIFICATE_PASSWORD`, `MACOS_NOTARY_KEY_BASE64`, `MACOS_NOTARY_KEY_ID`, `MACOS_NOTARY_ISSUER_ID`; `unnotarized` emits ad-hoc `-unnotarized.dmg`. Signed DMGs/submissions persist 7 days; use **Re-run failed jobs** to resume timeouts/query failures (check `notarytool history` if no ID was returned).

Local release scripts validate/package only and never publish. See [Installation](installation.md) and [Performance diagnostics](performance.md).
