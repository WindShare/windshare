# WindShare desktop

> This page outlines the desktop application's shape and vocabulary. The code under [`crates/`](crates/) and [`host/desktop/`](../host/desktop/) is the source of truth for specifics.

Native GPUI client (`windshare`) that shares local files and folders through the Go engine and saved CLI settings (`WINDSHARE_CONFIG_FILE`). Default runs and `--preview` share one UI: default runs enable `Share files`, `My shares`, `Preferences`, and `SuperShare` (via the top-left logo), while `--preview` also unlocks sample `Receive files`, `Transfers`, `Components`, and in-memory SuperShare redemption fixtures.

## Build and run

From the repository root, with stable Rust, Go, Node.js 24.2+, a C compiler, and GPUI prerequisites (Windows: MSVC target, Visual Studio C++ build tools, MinGW-w64 GCC on `PATH`, DirectX 11 GPU; macOS: macOS 13+ with Xcode Command Line Tools):

```sh
make desktop
make desktop DESKTOP_ARGS='--compact'
make desktop DESKTOP_ARGS='--live-share <path...>'
make desktop-preview
make desktop-preview DESKTOP_ARGS='--share-delay-ms=<ms>'
```

Make targets build [`cmd/windshare-host`](../cmd/windshare-host/) (`c-shared`) and stage the Go library beside the executable ([`build.mjs`](build.mjs)); the generated C header stays in the build output. Window dimensions and preview defaults live in [`lib.rs`](crates/windshare-desktop/src/lib.rs).

| Command | Behavior |
|---|---|
| `make desktop-package` | Builds a platform desktop package (`dist/desktop`): Windows Inno Setup installer (`.exe`, Classic or Sparse Explorer integration), Linux tarball (installers + Nautilus 43+/Dolphin/Nemo/Thunar integration) and `.deb` (when `dpkg-deb` is available; system-wide Nautilus 43+/Dolphin/Nemo integration, without Thunar), or macOS signed `.app` bundle tarball (installers + Dock/Services/CLI launcher integration); verifies the relocated host ([`package.mjs`](package.mjs)). |
| `make desktop-preview DESKTOP_CARGO_ARGS='--features motion-profile'` | Writes CPU `layout`/`prepaint`/`paint`, presentation-interval, and share-phase CSV samples (not GPU completion timing) to `windshare-motion-<pid>.csv` in the OS temp dir or `WINDSHARE_MOTION_PROFILE` ([`profiling/mod.rs`](crates/windshare-desktop/src/profiling/mod.rs)). |
| `make desktop-check`, `make sloc` | Runs Rust formatting, Clippy, desktop/host ABI tests, build checks, and source-size limits. |

`make desktop-package` defaults to the development channel with the release build profile. Development archives and `.deb` packages reuse a stable filename per platform, architecture and profile. For Linux or macOS releases set `WINDSHARE_INSTALL_CHANNEL=release` and `WINDSHARE_RELEASE_VERSION=vX.Y.Z` (or `WINDSHARE_PACKAGE_VERSION=X.Y.Z` for local builds).

## Windows installation

The Cargo target `windshare` always starts the desktop app, even with all features enabled. Windows packaging stages `windshare-bootstrap` as `windshare.exe` without replacing the development executable or its Go host.

Ordinary Windows builds need only `rc.exe` from the SDK. Packaging adds Inno Setup 6.5+ and `mt.exe`. Signing requires `signtool`, Sparse requires `makepri`, and signed Sparse also needs `makeappx`. Packaging prefers `WindowsSDKVersion`, then the newest complete SDK toolset for the build host. All packaged binaries must agree on x64 or ARM64.

- For releases set `WINDSHARE_INSTALL_CHANNEL=release` and `WINDSHARE_RELEASE_VERSION=vX.Y.Z`. Local builds can use `WINDSHARE_PACKAGE_VERSION=X.Y.Z.N` instead of a release tag. Choose the registration mode below and run `node desktop/package.mjs release`.
- **Classic** uses `WINDSHARE_WINDOWS_REGISTRATION_MODE=classic` for per-user Explorer integration. Signing with `WINDSHARE_SIGNING_THUMBPRINT` is optional.
- **Signed Sparse Package** uses `WINDSHARE_WINDOWS_REGISTRATION_MODE=sparse-msix`, `WINDSHARE_PACKAGE_PUBLISHER` and `WINDSHARE_SIGNING_THUMBPRINT` for a Windows-trusted certificate. This enables top-level Windows 11 Explorer and Windows Share integration.
- **Development** defaults to unsigned Classic. Set `WINDSHARE_WINDOWS_REGISTRATION_MODE=sparse-msix` for loose manifest registration in Windows 11 Developer Mode, or supply both signing variables to test a signed development package. Without an explicit version, only the package gets a time-based version so Cargo can reuse the compiled application.
- **Code signing** covers the application binaries, MSIX when present, Setup and its uninstaller. Set `WINDSHARE_SIGNING_TIMESTAMP_URL` to an RFC 3161 endpoint for trusted SHA-256 timestamps. Signed builds with `WINDSHARE_RELEASE_VERSION` require it. Local signing can run offline by omitting both variables.
- **Windows identity** stays with the installed `windshare.exe`. It loads the selected `windshare_desktop.dll` and its sibling Go host in-process, keeping path-based firewall rules applicable across repairs and upgrades. Explorer dispatches directly to that executable. Shortcuts share the channel's AppUserModelID or the registered sparse package ID.
- **Upgrades and repairs** stage a fresh directory under `versions`. After host verification, `windshare-active` selects the runtime and Explorer icon. Setup tests the new Explorer command in isolation before changing `windshare-integration`. A failed check keeps the new app and any previous command. Setup can recover a missing Classic record from the registered DLL, resume interrupted changes from `windshare-pending` and retry cleanup of mapped DLLs.
- **Removal** waits for Desktop to exit. Uninstalling from Windows Settings keeps personal settings and SuperShare activation. Reinstalling the same channel under the same Windows user reuses the original expiration date.

For unattended installation, `/DIR="D:\Apps\WindShare Desktop"` selects a dedicated folder. `/MERGETASKS="!contextmenu"` disables Explorer integration. The desktop shortcut is opt-in. Upgrades respect manual deletion. Use `/MERGETASKS="desktopicon"` to create it or `/MERGETASKS="!desktopicon"` to remove an installer-managed icon. The installer follows the Windows display language (English or Simplified Chinese).

Rerun Setup to repair a damaged installation. Setup returns `0` once the app is published, `20` if activation fails, or `21` if recovery is also incomplete. For a successful install, `/LOG` reports `desktop_completed` with `outcome=success` or `outcome=partial`. A `desktop_integration_warning` identifies unavailable sharing commands. Other failures retain Inno Setup's native exit codes. Old extensions awaiting cleanup do not block success.

Setup keeps the latest failure, integration warning or firewall warning in `%TEMP%\WindShare.Desktop-last-failure.log` or `%TEMP%\WindShare.Desktop.Development-last-failure.log`. `win32` identifies a Windows error and `child_exit` a child process exit code. `recovery_` fields describe a separate recovery failure. Match `operation` to a detailed `/LOG` trace, which may contain personal paths.

Release and development builds use separate directories under `%LOCALAPPDATA%\Programs` (`WindShare Desktop` and `WindShare Desktop Dev`), Inno Setup AppIds, COM CLSIDs, package names, and instance scopes. The [standalone CLI](../docs/installation.md#release-archives) shares account and relay settings. Older clients reject unknown fields, so update both clients when the configuration format changes. Official network provisioning remains a separate [release dependency](../deploy/network/README.md).

## Linux installation

`make desktop-package` produces a tarball (`install.sh` / `uninstall.sh`) and, when `dpkg-deb` is installed, a `.deb` package (`windshare-desktop-vX.Y.Z-linux-{x64,arm64}.{deb,tar.gz}` for release builds). Stamped releases (`WINDSHARE_RELEASE_VERSION=vX.Y.Z`) require `dpkg-deb` and `dpkg-shlibdeps`. CI and Release build inside the Ubuntu 22.04 (`glibc 2.35`) baseline container (`scripts/ci/linux/desktop/run-in-container.sh`; pass `--clean-room` to isolate caches and target artifacts, or set `WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1` for host loopback proxies; explicit `GOPROXY`/`GOSUMDB` and `CARGO_SOURCE_*`/`CARGO_REGISTRIES_*` mirror variables are forwarded) so packages run across Ubuntu 22.04+, Debian 12+, and newer distributions.

- System install (`.deb` or `sudo ./install.sh --system`): installs binaries under `/usr/lib/windshare` (or `windshare-dev`), top-level GNOME Files (Nautilus 43+) extension (`libwindshare-nautilus.so` symlinked into `nautilus/extensions-4`, `libnautilus-extension-4`), KDE Dolphin top-level Service Menu (Plasma 5 & 6), Cinnamon Nemo Action, desktop entry, and `hicolor` icons; does not configure XFCE Thunar (use current-user `./install.sh` for Thunar or older Nautilus). If Nautilus 43+ is already running, restart it with `nautilus -q` to pick up the extension; uninstall any prior `--user` install first so `~/.local/share` does not shadow `/usr/share`.
- Current-user install (`./install.sh`): installs under `~/.local/lib/windshare/<channel>` with KDE Dolphin Service Menu, Cinnamon Nemo Action, XFCE Thunar Custom Action (preserving system defaults from `/etc/xdg/Thunar/uca.xml`), and a GNOME Nautilus Script fallback (under **Scripts**, including GNOME 42 and earlier) when no system Nautilus extension is installed.
- If an archive install is interrupted, rerun `./install.sh` or use `./uninstall.sh` from the extracted archive with the same scope. The scripts use `flock` to prevent concurrent changes and `cmp` to verify staged copies.
- Remove the `.deb` with your package manager. For archives, run the installed `uninstall.sh` with `sudo` only for system installs. Remove the current system installation before switching formats. Archive removal preserves changed files and shared settings. Removing a user installation clears that channel’s SuperShare activation only when no system installation remains.

## macOS installation

`make desktop-package` requires macOS 13.0+ and Xcode Command Line Tools (`install_name_tool`, `iconutil`, `plutil`, `codesign`), and produces a tarball containing `WindShare.app` (or `WindShare Dev.app`), `install.sh`, and `uninstall.sh`. Signing is ad hoc when `WINDSHARE_MACOS_SIGN_IDENTITY` is unset, blank, or `-`. Any other identity enables hardened runtime and timestamping. Signing failures stop the build.

To build a [drag-and-drop image](../docs/installation.md#macos-desktop-macos-13) for the current Mac without Apple distribution credentials:

```sh
export WINDSHARE_INSTALL_CHANNEL=release WINDSHARE_RELEASE_VERSION=v1.2.3
make desktop-package
node desktop/install/macos/dmg.mjs release dist/desktop dist/desktop unnotarized
```

The app and host library must have the same CPU architecture. Keep one matching archive per input directory. The unnotarized DMG preserves the app signature.

Both commands write a `.sha256` file per artifact by default. To use a manifest, set `WINDSHARE_DESKTOP_CHECKSUM_MANIFEST` for both commands. A shared output directory keeps the archive and DMG in the same manifest. For [notarized distribution](../docs/validation.md#release-workflow), pass `notarized` and supply the five Apple inputs only to the DMG command.

If notarization times out, rerun the same command with the original archive and output directory. Only the three notary inputs are needed to resume. The signed image and receipt stay in `.<image-name>.notary/` until completion. If the archive changed or the receipt is missing, check `notarytool history` before moving that directory aside for a fresh submission.

GitHub Releases publish one DMG per Mac architecture. Use the local tarball if you need the `windshare` (release) or `windshare-dev` (development) desktop launcher.

| Scope | App folder | Launcher folder | Channel directory |
|---|---|---|---|
| User | `~/Applications` | `~/.local/bin` | `~/Library/Application Support/windshare/<channel>` |
| System | `/Applications` | `/usr/local/bin` | `/Library/Application Support/windshare/<channel>` |

- Run `./install.sh` for the current user or `sudo ./install.sh --system` for all users. Both refresh Finder Services and warn about another installation of the same channel.
- Re-run to upgrade or recover an interrupted install in the same scope. The installer verifies the staged bundle before replacement. If files changed during recovery, it preserves the backups and reports their locations. Move an unrecognized or modified same-name app aside first. A conflicting `windshare` or `windshare-dev` command is kept and only the launcher is skipped.
- For installs made with this version, run `uninstall.sh` in the channel directory (use `sudo` for system installs). It removes the records and any app or launcher matching the receipt, preserving preferences and SuperShare activation.

### Switching to a DMG

Quit the app and remove only the script installation of the same channel before copying the DMG app. **WindShare Dev** (`development`) and **WindShare** (`release`) can coexist. Avoid older user uninstallers, which can erase activation even if another copy exists.

- If the channel directory contains a `receipt`, run the uninstaller from a **current tarball of that channel**. Use `./uninstall.sh --user` or `sudo ./uninstall.sh --system` for the corresponding scope.
- Without a receipt or current tarball, move aside only the old app, its original launcher and its channel directory. Leave custom commands and `windshare/desktop/` intact. This also applies to early `install-meta.sh` installs before rerunning `install.sh`.

## Behavior

- **Native file-manager entry points**: Windows Explorer (**Share with WindShare**) and Windows Share Target, Linux GNOME Nautilus, KDE Dolphin, Cinnamon Nemo, and XFCE Thunar, and macOS Dock icon drops, explicit `open -a`, and Finder **Services** (**Share with WindShare** / **用 WindShare 分享** via `NSServices`) all submit the complete file/folder selection to a single application instance per channel (logon-session-scoped Named Pipe on Windows; `(uid, channel)`-scoped `flock` + `SO_PEERCRED` Unix domain socket with a graphical-session guard and `XDG_ACTIVATION_TOKEN` forwarding on Linux; `(uid, channel)`-scoped `flock` + `getpeereid` Unix domain socket under `confstr(_CS_DARWIN_USER_TEMP_DIR)` on macOS). A new share restores the window, dismisses quit prompts, and keeps previous tasks running. It cancels open pickers on Windows and supersedes their results on Linux and macOS. The desktop reports invalid selections in place without creating a share or interrupting the current interaction.
- **macOS boundaries**: `CFBundleDocumentTypes` declares `Viewer` + `LSHandlerRank = None` (`public.item`, `public.folder`) so Dock drops and `open -a` work without claiming default openers or appearing in Finder's **Open With** list; a sandboxed Finder **Share** Extension is intentionally omitted until official Developer ID signing and notarization. Installed CLI wrappers and external symlinks use `NSWorkspace` to open the bundle without Launch Services prompts. Startup failures go to stderr without waiting for an app dialog. If macOS needs confirmation, open the app in Finder and retry. The CLI waits up to 30 seconds for the main window to accept the request over IPC, without waiting for connectivity or a share link. Cold starts forward `WINDSHARE_CONFIG_FILE`, `WINDSHARE_TRACE`, `WINDSHARE_MOTION_PROFILE`, and `RUST_LOG`. Direct and unbundled launches elect in place. Evicted cloud placeholders (`SF_DATALESS` and legacy `.icloud` stubs) are rejected or omitted without downloading (best-effort via pre-open `Lstat`).
- **macOS configuration**: Without `WINDSHARE_CONFIG_FILE`, the launcher reuses the running app. An explicit path must match its settings directory and filename, which also identify account and state files. For a different configuration, run `wind share <path...>` independently or quit the app after active tasks finish and retry.
- **Sharing**: Native pickers and drag-and-drop submit mixed files and folders as one share without scanning descendants or copying sources; the UI displays selected-root names, types, and known file sizes while directory totals remain unknown. The home spirit floats and responds to the pointer and clicks. Shares use the Whirl entrance by default; Preferences also offers the original Paper entrance. Each run keeps its selected entrance while waiting for relay admission; the system's reduced-motion preference skips decorative transitions. `My shares` provides search, filter, and grid/list views, retaining preparing, live, and finished tasks across navigation and control reconnects; `Stop sharing` ends the current task, and `Share again` starts a new task from the retained selection.
- Choose **Pickup code** on a live share for a two-minute, single-use code. Official frontends with a signed-in account and supported self-hosted sites also allow repeat pickups while sharing. Collapsing the panel keeps the code active. Turning it off blocks new pickups without interrupting existing downloads.
- **Sharing network**: Preferences shows the current relay selection and official relay account. Automatic selection supplements enabled custom relays with the built-in network. Choose **Custom relays only** to limit sharing to your selection. From **Choose relays**, add a relay or change the receiver website. Account-enabled services offer **Sign in to this service**. Match the device code in your browser to authorize this relay. Node owners can still pair through the management console. A blocked share can retry with saved settings.
- **Official relay account**: First use sets up the account on this device. Set a username and password to use its allowance on another device, or sign in to an existing account for new shares. In **View account**, set a nickname once every 30 days or verify a new email address. If WindShare cannot save the verification request, resolve the storage problem and enter the code before quitting. You may need a new code after a restart.
- **Preferences and navigation**: Persists appearance (`system`, `light`, `dark`), language (`system`, `en`, `zh-CN`), share animation (`whirl`, `paper`), and notifications (`enabled`, `disabled`) under `windshare/desktop/` in the OS config directory; `--preview` also toggles transfer details. `Ctrl+N` starts a new share, `Ctrl+K` searches shares, `Esc` closes overlays, and controls support `Tab` and `Enter`/`Space`.
- **SuperShare**: Clicking the top-left logo opens `SuperShare` with local payment confirmation and online code redemption. At build time, `WINDSHARE_SUPERSHARE_ORIGIN` overrides the default HTTPS origin (`https://donate.ourworld.top`). An empty value disables redemption. Default runs persist activation under `windshare/desktop/<channel>/supershare` in the local app data directory. One-month activations expire locally after 30 days. Windows and macOS preserve settings and activation on uninstall. Linux clears activation when removing a user installation without a system copy of the same channel. `--preview` keeps SuperShare in memory and adds local redemption fixtures (`SUPER-PREVIEW` succeeds, `OFFLINE-PREVIEW` shows a connection error, other codes fail; see [`supershare/state.rs`](crates/windshare-desktop/src/supershare/state.rs)).
- **Preview (`--preview`)**: `--share-delay-ms=<ms>` adjusts simulated share latency with local fixtures and no network or payment requests.
- **Logs and shutdown**: Rotating desktop and host logs write asynchronously via bounded queues under `WindShare/logs` in the OS cache directory ([`logging/`](crates/windshare-desktop/src/logging/), [`diaglog/`](../internal/diaglog/)); unavailable log storage does not prevent sharing. [Desktop diagnostics](../docs/diagnostics.md#desktop-diagnostics) covers browser and sender capture. `WINDSHARE_TRACE=1` arms sender trace at launch and `RUST_LOG` controls Rust traces. Closing the window or quitting from macOS (Dock, app menu, or `⌘Q`) asks once before interrupting work. Idle sessions exit without prompting. Shares stop before background cleanup. Downloads can resume from saved progress.

## Code

| Crate / package | Role |
|---|---|
| [`crates/windshare-desktop`](crates/windshare-desktop/) | GPUI shell, pages, `live/` engine bridge, animations, localization, preferences, logging, and profiling (`motion-profile`) |
| [`crates/windshare-host`](crates/windshare-host/) | C ABI loader (loads the sibling Go library), reconnecting loopback WebSocket client, and coalesced task model waking GPUI on changes |
| [`crates/windshare-activation`](crates/windshare-activation/) | Native share intents, single-instance election/IPC (Windows logon-session Named Pipe, Linux `(uid, channel)` Unix domain socket with graphical-session guard + Wayland `xdg-activation-v1`, and macOS `(uid, channel)` Unix domain socket + Launch Services bundle handoff), cancellable Windows picker, Windows Share acquisition, and macOS `openURLs` / `NSServices` integration |
| [`crates/windshare-shell`](crates/windshare-shell/) | Native file-manager shell extensions (Windows Explorer COM command and Linux `libnautilus-extension-4` menu provider) capturing complete selections and handing off to the dispatcher |
| [`crates/windshare-ui`](crates/windshare-ui/) | Owned tokens, primitives, native IME input, QR rendering, and Manrope font ([OFL](crates/windshare-ui/assets/fonts/OFL.txt)); Windows Chinese text uses Microsoft YaHei UI |
| [`cmd/windshare-host`](../cmd/windshare-host/), [`host/desktop`](../host/desktop/) | Go `c-shared` lifecycle ABI, engine ownership, and control server pushing coalesced snapshots (with active-work refresh fallback) |

[`Cargo.toml`](Cargo.toml) pins GPUI dependencies and optimizes GPUI crates in `dev` builds while keeping application crates unoptimized.

## Design

See [`docs/ui-design.md`](../docs/ui-design.md).
