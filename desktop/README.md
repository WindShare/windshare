# WindShare desktop

> Outlines the desktop app's shape, build/packaging contract, and runtime boundaries. Code under [`crates/`](crates/) and [`host/desktop/`](../host/desktop/) is the source of truth.

Native GPUI client (`windshare`) backed by the Go engine ([`cmd/windshare-host`](../cmd/windshare-host/)) and shared CLI config (`WINDSHARE_CONFIG_FILE`). Default runs and `--preview` share one UI; `--preview` unlocks sample `Receive files`, `Transfers`, `Components`, and in-memory SuperShare fixtures.

## Build and run

Needs stable Rust, Go, Node.js 24.2+, a C compiler, and GPUI prerequisites (Windows: MSVC target, VS C++ build tools, MinGW-w64 GCC on `PATH`, DX11 GPU; macOS: macOS 13+ with Xcode CLT). From the repo root:

```sh
make desktop                                       # Build host + run
make desktop DESKTOP_ARGS='--compact'              # Compact window
make desktop DESKTOP_ARGS='--live-share <path...>' # Launch into a share
make desktop-preview                               # Preview (--share-delay-ms=<ms>)
make desktop-package                               # Build platform package
make desktop-check                                 # Fmt, Clippy, tests, build
```

[`build.mjs`](build.mjs) builds `cmd/windshare-host` (`c-shared`) and stages the Go library beside `windshare`; window/preview defaults live in [`lib.rs`](crates/windshare-desktop/src/lib.rs). Pass `DESKTOP_CARGO_ARGS='--features motion-profile'` to `make desktop-preview` for CPU frame/phase CSV samples (`windshare-motion-<pid>.csv` in temp dir or `WINDSHARE_MOTION_PROFILE`). Run `make sloc` for file-size limits.

## Packaging

`make desktop-package` outputs release-profile packages to `dist/desktop` (default channel: `development`) and verifies the relocated host ([`package.mjs`](package.mjs)). For releases set `WINDSHARE_INSTALL_CHANNEL=release` and `WINDSHARE_RELEASE_VERSION=vX.Y.Z` (or `WINDSHARE_PACKAGE_VERSION` locally). End-user installation and repair live in [`docs/installation.md`](../docs/installation.md).

- **Windows**: Inno Setup `.exe` (Inno Setup 6.5+, Windows SDK tools; matching `x64`/`arm64`). Stages `windshare-bootstrap` as `windshare.exe`, loading `windshare_desktop.dll` + Go host in-process so firewall rules stay bound to one path. `WINDSHARE_WINDOWS_REGISTRATION_MODE` selects `classic` (dev default) or `sparse-msix` (Win11 top-level Explorer + Windows Share; signed builds require `WINDSHARE_PACKAGE_PUBLISHER` and `WINDSHARE_SIGNING_THUMBPRINT`, plus `WINDSHARE_SIGNING_TIMESTAMP_URL` on releases). Channels isolate install folders, AppIds, CLSIDs, package names, and instance scopes.
- **Linux**: `.tar.gz` (`install.sh`/`uninstall.sh`) and `.deb` (`dpkg-deb`; stamped releases also need `dpkg-shlibdeps`). CI/Release builds in the Ubuntu 22.04 (`glibc 2.35`) container via [`run-in-container.sh`](../scripts/ci/linux/desktop/run-in-container.sh). System installs wire Nautilus 43+ (`libwindshare-nautilus.so`), Dolphin, and Nemo; user installs add Thunar and a Nautilus Script fallback.
- **macOS**: Needs macOS 13+ and Xcode CLT; builds `.tar.gz` (`WindShare[.app | Dev.app]`, `install.sh`/`uninstall.sh`), ad-hoc signed unless `WINDSHARE_MACOS_SIGN_IDENTITY` is set. Build a DMG from a single-arch archive directory:

```sh
node desktop/install/macos/dmg.mjs release dist/desktop dist/desktop unnotarized
```

Use `notarized` per [release workflow](../docs/validation.md#release-workflow); set `WINDSHARE_DESKTOP_CHECKSUM_MANIFEST` to share one checksum manifest.

### Switching to a DMG

Quit the app and remove only the same-channel `install.sh` install before copying the DMG (`WindShare` and `WindShare Dev` coexist); avoid older user uninstallers, which can erase SuperShare activation.

- If `~/Library/Application Support/windshare/<channel>` (or `/Library/...`) has a `receipt`, run `./uninstall.sh --user` or `sudo ./uninstall.sh --system` from a **current tarball of that channel**.
- Otherwise move aside only the old app, its launcher (`~/.local/bin` or `/usr/local/bin`), and its channel directory; keep `windshare/desktop/`.

## Runtime boundaries

- **Single-instance activation**: OS share entry points (Windows Explorer/Share Target, Linux Nautilus/Dolphin/Nemo/Thunar, macOS Dock/`open -a`/Finder Services) dispatch to one instance per channel via a logon-session Named Pipe (Windows) or `(uid, channel)` `flock` + peer-cred Unix socket (Linux/macOS).
- **macOS launch**: `CFBundleDocumentTypes` uses `Viewer` + `LSHandlerRank = None` (Dock drops/`open -a` without claiming default openers or **Open With**); no sandboxed Finder Share Extension without Developer ID notarization. CLI wrappers hand off via `NSWorkspace`, require matching `WINDSHARE_CONFIG_FILE` on warm reuse, and reject evicted cloud stubs (`SF_DATALESS`, `.icloud`) without downloading.
- **State & SuperShare**: Shares submit roots lazily without scanning descendants or copying sources. Preferences persist in `<config>/windshare/desktop/`; SuperShare activation persists per channel in `<local-data>/windshare/desktop/<channel>/supershare` (`WINDSHARE_SUPERSHARE_ORIGIN` overrides the build-time endpoint, empty disables; `--preview` uses in-memory `SUPER-PREVIEW` / `OFFLINE-PREVIEW`). Older clients reject unknown fields in shared CLI/desktop config.
- **Logs & shutdown**: Rotating async logs write to `<cache>/WindShare/logs`; `WINDSHARE_TRACE=1` arms sender trace at launch and `RUST_LOG` filters Rust logs ([desktop diagnostics](../docs/diagnostics.md#desktop-diagnostics)). Quitting prompts once only when interrupting active work.

## Code

| Crate / package | Role |
|---|---|
| [`windshare-desktop`](crates/windshare-desktop/) | GPUI shell, pages, `live/` engine bridge, animations, i18n, preferences, logging, profiling |
| [`windshare-host`](crates/windshare-host/) | C ABI loader for sibling Go lib, reconnecting loopback WS client, coalesced task model |
| [`windshare-activation`](crates/windshare-activation/) | Native share intents, single-instance IPC, Windows picker/Share, macOS `openURLs`/`NSServices` |
| [`windshare-shell`](crates/windshare-shell/) | Shell extensions (Windows Explorer COM command, Linux `libnautilus-extension-4` provider) |
| [`windshare-ui`](crates/windshare-ui/) | Design tokens, primitives, native IME input, QR rendering, bundled Manrope font |
| [`cmd/windshare-host`](../cmd/windshare-host/), [`host/desktop`](../host/desktop/) | Go `c-shared` lifecycle ABI, engine ownership, loopback control server pushing snapshots |

[`Cargo.toml`](Cargo.toml) builds `gpui-pre` at `opt-level = 2` in `dev` while keeping app crates unoptimized. UI design: [`docs/ui-design.md`](../docs/ui-design.md).
