# Validation

WindShare's validation entry points are local `make` gates, ordinary GitHub CI, weekly suites, and a manual release workflow.

Go process E2E, `integration/relayv2` and browser product scenarios build Rust
`relay-native` once per suite; product scenarios also build Go `wind`. They require
the installed stable Rust toolchain; browser scenarios also need browser prerequisites.
Cargo retains its incremental cache; each suite runs its own executable copy.
Go relay fixtures share `internal/testrelaynative` for isolated SQLite, readiness
and bounded process ownership. `integration/relayv2` also owns relay-set candidate
isolation, reconnection after lane-slot reuse, session shutdown and receive recovery with one
download job and output reservation. Process E2E verifies STOP independently on
two relays before and after restart. CLI cancellation tests inject relay cleanup;
short relay-set tests inject dials and clocks. Short Go tests do not build Rust.
Go race instrumentation applies only to Go children.

## Local gates

Run `make` from the repository root with locally installed tools. To match CI, use the latest patch of the [configured Go version](../.github/actions/setup-go/action.yml) and the `gopls` and `golangci-lint` versions pinned in [Static analysis](../.github/workflows/ci.yml). Platform targets run `scripts/ci/linux/<target>.sh` or `scripts/ci/windows/<target>.ps1`.

| Command | Runs |
|---|---|
| `make check` | `rust` and `desktop-check`, then Go short tests, Web/Consoles typecheck, Consoles ESLint and embedded bundle verification, and Web unit tests. |
| `make ci` | The ordinary gate set, serially. |
| `make ci-parallel` | The same gates in three concurrent lanes: `short-go vectors rust desktop-check e2e hygiene workflow-lint sloc`, `web browser`, and `gopls lint vet`. |
| `make ci-full` | `ci`, `long-go`, and the weekly browser supplement (excludes standalone Cloudflare Worker Miniflare and live checks). |
| `make short-go` | Pinned SCTP state tests, then non-core and core short tests with race detection and coverage verdicts. |
| `make race` | Short tests with race detection. |
| `make coverage` | Short tests with coverage verdicts. |
| `make vectors` | Shared protocol, signed network directory/authority, signaling, and CLI trace vectors. |
| `make vectors-update` | Regenerates protocol vectors. |
| `make rust` | Cargo fmt, Clippy, native tests, doctests, coverage, and wasm builds. |
| `make desktop-check` | Desktop workspace: Cargo fmt, strict Clippy, non-UI tests (including native host ABI and artifact staging), and native build; requires Node.js, Go, a C compiler, and GPUI prerequisites. |
| `make web` | Web and Consoles ESLint, Consoles typecheck and embedded bundle verification, Web TypeScript/Vite build, and Vitest. |
| `make e2e` | `TestUserTraceCriticalSenderRelayReceiver` over real CLI processes. |
| `make browser` | Chromium relay smoke and short browser contracts. |
| `make browser-weekly` | `browser` plus Firefox/WebKit contracts and product routes, progressive catalog, direct and parallel TURN routes, and Pion interop. |
| `make long-go` | Long E2E, integration, catalog, and output-runtime suites. |
| `make hygiene` | gofmt, whitespace, release packaging contracts, pinned-Pion reproduction, generated Unicode tables, dependency boundaries, and package ownership. |
| `make workflow-lint` | actionlint. |
| `make lint` | golangci-lint over production packages. |
| `make vet` | `go vet` over production packages. |
| `make gopls` | gopls diagnostics at hint severity over tracked and non-ignored new Go sources. |
| `make sloc` | sloc-guard source-size limits. |

The ordinary gate set shared by `make ci` and `make ci-parallel`:

```text
short-go vectors rust desktop-check web e2e browser hygiene workflow-lint lint vet gopls sloc
```

### Web boundaries

`make web` checks resolved TypeScript dependencies, including type imports, re-exports, aliases, and dynamic imports. Application and reusable modules cannot depend on UI/React. Protocol contracts cannot reach runtime implementations; sessions cannot reach connectivity, transport, or storage implementations. UI invokes application commands and diagnostic services; its only output API is `output/model/**`. Models expose immutable facts and pure queries, with no transitive access to output implementations, application, UI/React, or concrete connectivity.

`transfer/**` owns receive intent, lifecycle, output ports, and failure contracts; it cannot reach `output/**`, application composition, or UI, even through shared modules. Browser route coordination lives in `application/receive`; storage execution, journals, and file ownership stay in `output/**`.

### Go packages

Transport production dependencies cannot reach `connectivity/**`, including through wrappers; `make hygiene` checks Linux, Windows, and macOS graphs. Pion connection setup belongs to `connectivity/pionpeer`; frame delivery stays in `transport/webrtc`.

The root `go.mod` owns all production Go packages. Its `ignore ./desktop` directive keeps the independent Cargo workspace and local reference fixtures outside Go package discovery; `make desktop-check` owns desktop validation. Core is `./core/...`; non-core is the remainder. Core production packages cannot import non-core WindShare packages or concrete networking and transport implementations. Native `osfs/**` fixtures are allowed only in the core test graph delta. Production `cmd/**` and `host/**` files cannot import `connectivity/**`, `transport/**`, or `relay/**`; the engine boundary gate follows exported aliases, fields, methods, and factory signatures in every public `engine/**` package including wrappers in core, to reject native types in the application API. Shared engine code cannot import `osfs/**` or `adapters/**`; hosts assemble these implementations. Engine and production hosts (`cmd/wind`, `cmd/windshare-host`, `host/**`) cannot import test-support packages; e2e milestones are derived from ordinary observation traces. Go gates run with `GOWORK=off` and `GOTOOLCHAIN=local`.

Coverage is gated on the core and non-core totals and on each package, with no per-file floor. Verdicts stage only profile-listed sources to avoid scanning build output. The thresholds live in `.testcoverage.yml` and `core/.testcoverage.yml`. `internal/perfevidence`, `spikes/webrtc`, and `testdata/connectivity/sctp-rack-public-20261030` are explicitly approved evidence modules outside the production set.

`make gopls` checks tracked and non-ignored new Go sources in sequential, fixed platform/tag sessions. Hints cover selected files; compile errors also cover active sibling files in their packages. Additional tag profiles live in `scripts/ci/gopls/profiles.json`; uncovered sources fail with their path. Real-gopls contracts verify cross-platform tags, sibling diagnostics, and environment isolation. Pinned Pion sources are excluded only after hash, replacement, and patch reproduction checks.

### Rust relay

`relay-rust/` is an independent Cargo workspace with build output in `.target/`. `make rust` runs through `rustup run stable` and needs the root Go toolchain because native relay tests build the shared Go client from `relay-rust/tests/_goclient`. Cargo commands use `--locked`.

`make rust` runs:

- `cargo fmt --all -- --check`;
- Clippy over native targets with `-D warnings`, and over the Cloudflare relay and account authority for `wasm32-unknown-unknown`;
- native tests with line-coverage verdicts for the workspace and each package;
- doctests;
- wasm builds of `windshare-relay-core`, `windshare-relay-cloudflare` and `windshare-network-authority`.

## Ordinary GitHub CI

[CI](../.github/workflows/ci.yml) runs on pull requests, manual dispatches, and `main` pushes in `WindShare/windshare` (forks skip automatic push CI unless `WINDSHARE_CI_ENABLED=true`, so syncing for self-hosting avoids unnecessary runs). A newer run cancels an older in-progress run of the same ref.

Dedicated desktop runners use `make -j2 -f scripts/ci/rust/gates.mk desktop-check`. Formatting must pass first. Installer tests then run alongside Clippy and Rust tests. Both must pass before the native build. Local gates keep their serial desktop checks and two Cargo workers.

| Job | Runs |
|---|---|
| Static analysis | Hygiene, source-size checks, workflow lint, Go lint, and gopls. |
| Non-core Go | Vet, production build, short race tests, coverage, and production output on the release ext4 fixture. |
| Core Go | Vet, short race tests, coverage, and protocol vectors. |
| Rust relay (Linux) | Full `make rust` gate. |
| Rust relay (Windows) | `cargo test -p windshare-relay-native --locked`: native unit and process integration tests, without workspace coverage or Wasm builds. |
| Rust desktop (Linux) | Ubuntu 22.04 (`glibc 2.35`) baseline container packaging development `.deb` and `.tar.gz`, auditing ELF GLIBC/Nautilus ABI and tarball layout/ownership, and smoke-testing real `apt` install/reinstall/remove plus user/system archive lifecycles on Ubuntu 22.04. |
| Rust desktop (Windows) | Desktop checks including bootstrap dispatch with a missing runtime. |
| Windows installer recovery | Inno Setup fixtures exercise interrupted upgrades, rollback, repair and removal. |
| Windows desktop packaging and installation | Check host startup and signing. Test Classic upgrades, removal and channel isolation on the installer uploaded alongside Sparse. Manual runs also install and remove Sparse on a fresh runner. |
| Rust desktop (macOS) | Signed archive, DMG mount/copy and `--host-check`, staged install/uninstall, Launch Services file associations, and packaged CLI handoff (cold/warm, configuration, early exit, environment, profiler output). |
| Web | Lint, build, and unit tests (Web and Consoles). |
| Go E2E | The critical sender/relay/receiver process test. |
| Chromium relay smoke | Relay smoke, sustained native-size block bursts, and session isolation. |
| Chromium browser contracts | Short component contracts, independently of native toolchains and smoke tests. |
| Windows | Native build, vet, and short tests. |
| FAT/exFAT (Linux) | Disposable image remounts verify partial reuse, publication, and owned cleanup after native IDs change. |
| macOS (arm64 and amd64) | Each runner builds its native CLI and relay, runs the output/recovery suites, and captures APFS evidence for CLI file/folder downloads and SIGKILL recovery. |

**Manual macOS checks**

- **Tarball launcher.** Start a share with the installed `windshare --live-share <file>`, begin a browser download, then close Terminal. Verify the download finishes, the original link still works, and a Finder share reaches the same app.
- **DMG.** Before the first DMG release and after changes to installation or signing, check the matching candidate on Apple Silicon and Intel. Record the version, macOS version, chip, notarization status and results.

  1. On a clean Mac, download the DMG in a browser, verify its checksum, drag WindShare to Applications and eject the image. Launch from Applications without manually registering the app. A notarized build should open without a security override. Compare any unnotarized warning with the [first launch guide](installation.md#macos-desktop-macos-13).
  2. Start a share and download it in a browser. Send files and folders via Finder **Services**, a Dock drop and `open -a WindShare ./MyFolder`. Each selection should reach the same instance intact and the first download should finish.
  3. Separately, start with an earlier build, a saved preference and a time-limited SuperShare activation. Quit and replace the app with the candidate. After checking the upgrade, quit, move the app to Trash and reinstall. On both launches, verify the same user and channel retain the preference and original expiry date.

**Private relay verification** checks the embedded console, deployment scripts, prebuilt bundle
packaging/dry-run smoke, and local Miniflare access and managed TURN contracts on relay-related
pull requests and `main` pushes (upstream, or forks with `WINDSHARE_CI_ENABLED=true`).
**Deploy private relay** deploys self-contained prebuilt release bundles
(`windshare-cloudflare-vX.Y.Z.tar.gz`) verified with `SHA256SUMS` and the release Sigstore
attestation asset (`windshare-release-vX.Y.Z.attestation.json`).
**Deploy private relay (main source)** runs **Private relay verification** without bundle
packaging smoke before building from source. Frontend-only builds skip relay verification and Rust.
Both workflows join the same `cloudflare-relay` queue before verification and process each eligible run in turn.
`CLOUDFLARE_AUTO_DEPLOY` selects one automatic path on default-branch `main` pushes —
`release` checks the verified bundle against the active deployment on every push,
and `source` builds relevant source changes.
See the [Cloudflare deployment guide](deploy/cloudflare-relay.md).

For the workflow checks, run `npm --prefix scripts/ci/workflows ci --ignore-scripts` once.
`node --test scripts/ci/workflows/*.test.mjs` checks release authority and Cloudflare deployment decisions
offline. Static CI and `bash scripts/ci/release-workflow.tests.sh` run the same tests.

Run the local Worker contracts with `npm run test:access` in `relay-rust/crates/relay-cloudflare`.
`make hygiene` covers first deployment, updates and failure recovery offline. Standalone Worker
checks stay outside `make ci-full` and `make browser-weekly` so core local gates do not require
`worker-build` or Wrangler/Miniflare dependencies. To run the opt-in live check, install Rust
stable with `wasm32-unknown-unknown`, `worker-build`, Go, pnpm, Web dependencies, Playwright
Chromium (`pnpm -C web exec playwright install chromium`), and the pinned Wrangler/Miniflare
dependencies (`npm ci` in `relay-rust/crates/relay-cloudflare`), set
`CLOUDFLARE_API_TOKEN` / `CLOUDFLARE_ACCOUNT_ID`, then run
`node scripts/deploy/cloudflare/smoke.mjs`. It creates an isolated relay and companion console,
imports a per-device credential, verifies separate origins, managed-TURN issuance and Chromium
transfer when available, registration and retained STOP receipts across `full` → `relay-only` → `full`
updates, then deletes its Workers and temporary files. With the same local prerequisites (minus
Cloudflare credentials), `npm run test:managed-turn:browser` in
`relay-rust/crates/relay-cloudflare` runs the isolated local-Worker discovery, credential
issuance, and Chromium transfer check without a Cloudflare account.

CI calls the reusable [native output workflow](../.github/workflows/native-output.yml) on every pull request and `main` push. Manual runs can enable `macos_fat32` to check destination admission and file identity on a disposable FAT32 image.

## Weekly CI

[Weekly Product Stability](../.github/workflows/weekly.yml) runs every Sunday at 04:23 UTC in `WindShare/windshare` (forks skip scheduled runs unless `WINDSHARE_CI_ENABLED=true`, so enabling Actions for self-hosting avoids weekly multi-OS runs) and can also be started manually. It contains:

- Linux and Windows integration tests;
- named long-running Go E2E and catalog tests;
- Linux and Windows output and process-restart tests;
- progressive catalog, direct and parallel TURN routes, isolated local-Worker managed TURN browser transfer, and browser/Pion interoperability scenarios;
- Firefox and WebKit product scenarios and component contracts (including native-size relay bursts);
- Windows browser and process smoke tests;
- Linux and Windows native-output release-artifact checks, plus the Linux relay container build/probe.

## Release workflow

[Source and Binary Release](../.github/workflows/release.yml) runs manually from the default branch with an exact commit SHA and a root `vX.Y.Z` version. The candidate and the workflow commit must both remain in the default branch's history.
Resolution, publication and retries use helpers from the original workflow commit. Start a new run to pick up helper fixes.
The candidate must match the publisher's [archive layout](../scripts/ci/_releaseassets/layout). Official frontend bundles carry this declaration so hosts can reject incompatible mirror switches.

Linux (ext4) and Windows (NTFS) verification jobs reconstruct the deterministic source bundle directly from commit blobs, including the pinned Pion SCTP nested module, licenses, manifest, and patch, then run the build, vet, vulnerability, test, and unprivileged native-output certification gates using precompiled test binaries. In parallel, `native-output` runs [native-output.yml](../.github/workflows/native-output.yml) pinned directly to that exact commit SHA (using the checkout and `go.mod` cached toolchain rather than reconstructing `_sourcebundle`) on `macos-26` (arm64), `macos-26-intel` (amd64), and FAT/exFAT remount fixtures, while `console-bundle` verifies embedded `console-dist/` bundles against a clean rebuild. Verification jobs cache the resolved `govulncheck` binary and Cargo test builds (via `CARGO_TARGET_DIR`), while Linux owns upstream Pion patch replay and both platforms run the full extracted module, native, integration, and E2E suites.

In parallel, clean-room packaging jobs reconstruct the same source bundle: `cli-binaries` cross-compiles pure-Go (`CGO_ENABLED=0`) `windshare-cli` archives for macOS (`darwin-{arm64,x64}.tar.gz`), Linux (`linux-{x64,arm64}.tar.gz`), and Windows (`windows-{x64,arm64}.zip`), and `cli-macos-smoke` verifies, extracts, installs, and executes the packaged `darwin` archives on real `macos-26` and `macos-26-intel` hosts; `relay-binaries` builds standalone static-musl Linux `wsrelay` archives for both `linux-amd64` (`x86_64-unknown-linux-musl` on `ubuntu-latest`) and `linux-arm64` (`aarch64-unknown-linux-musl` on `ubuntu-24.04-arm`), stamps each binary with the release version and commit SHA, probes `wsrelay --version`, and boots each packaged binary twice (under QEMU's baseline x86-64 CPU on amd64, natively on arm64) to verify SQLite restart and reported build identity. Also in parallel, `cloudflare-bundle` runs directly from a verified clean checkout of that exact commit SHA (rather than reconstructing `_sourcebundle`), builds the Web receiver and Wasm Worker (`worker-build --release --locked`) without a shared Rust cache, packages the self-contained `windshare-cloudflare-vX.Y.Z.tar.gz` bundle (prebuilt Wasm Worker, Web receiver assets, `wrangler.toml`, deployment scripts, and pinned Wrangler lockfile) before running tests, then verifies the archive, installs Wrangler inside the extracted bundle, dry-run smokes all deployment modes without Rust or pnpm, and verifies the deployment script and local Miniflare/Go access contracts.

Desktop packaging uses clean checkouts of the certified SHA without shared Cargo caches.

- `desktop-windows` builds the x64 Inno Setup installer and checks install, PE metadata, Explorer activation, upgrade, uninstall, `--host-check`, CLI and PATH isolation.
- `desktop-linux` builds amd64 and arm64 packages on Ubuntu 22.04 (glibc 2.35), audits Debian metadata, ABI and tar layout, and checks user/system archive installs and apt lifecycles on Ubuntu 22.04, Ubuntu 24.04 and Debian 12.
- `desktop-macos-build` saves a checksummed app archive per CPU. `desktop-macos-image` prepares the DMG. `desktop-macos` finishes notarization when requested, mounts the image and tests the copied app on the matching Mac. Both architectures must pass before publication.

**Mac distribution.** The release input `macos_distribution` defaults to `notarized`. Set `MACOS_CERTIFICATE_P12_BASE64` (Developer ID Application certificate and private key) and `MACOS_CERTIFICATE_PASSWORD` as GitHub Actions secrets. Add the App Store Connect team key as `MACOS_NOTARY_KEY_BASE64` with `MACOS_NOTARY_KEY_ID` and `MACOS_NOTARY_ISSUER_ID`. Missing inputs stop the workflow before builds.

**Recovery.** Actions keeps the signed DMG and submission record for seven days after upload. If the 30-minute wait times out or a query fails, use **Re-run failed jobs** in the same run to resume the original submission. A missing or mismatched checkpoint blocks completion. If submission itself failed without a confirmed ID, check `notarytool history` before retrying. For a rejection, inspect the logged issues and fix the cause before resubmitting. Only the stapled, verified image enters the notarized release checksums.

Choose `unnotarized` explicitly to publish without Apple credentials. These images preserve the app’s ad-hoc signature and carry the `-unnotarized.dmg` suffix.

After comparing all packaged source bundles byte for byte against both verification digests, `publish` assembles one unified `SHA256SUMS`, renders and uploads Homebrew `Formula/wind.rb` via `_homebrewformula`, generates GitHub build provenance attestations and stages the release Sigstore bundle (`windshare-release-vX.Y.Z.attestation.json`, outside `SHA256SUMS`), creates the immutable version tag, and publishes all archives and the attestation bundle. When `HOMEBREW_TAP_REPO` and `HOMEBREW_TAP_TOKEN` are configured, `homebrew-tap` commits the rendered formula to the tap repository.

Local release scripts validate and package but never publish. See [installation](installation.md) for the supported clone, source-bundle, and binary paths.

Performance measurements are optional local diagnostics; see [Performance diagnostics](performance.md).
