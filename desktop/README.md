# WindShare desktop

> This page outlines the desktop application's shape and vocabulary. The code under [`crates/`](crates/) and [`host/desktop/`](../host/desktop/) is the source of truth for specifics.

Native GPUI client (`windshare`) that shares local files and folders through the Go engine and saved CLI settings (`WINDSHARE_CONFIG_FILE`). Default runs and `--preview` share one UI: default runs enable `Share files`, `My shares`, `Preferences`, and `SuperShare` (via the top-left logo), while `--preview` also unlocks sample `Receive files`, `Transfers`, `Components`, and in-memory SuperShare redemption fixtures.

## Build and run

From the repository root, with stable Rust, Go, Node.js, a C compiler, and GPUI prerequisites (Windows is the verified platform: MSVC target, Visual Studio C++ build tools, MinGW-w64 GCC on `PATH`, DirectX 11 GPU):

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
| `make desktop-package` | Builds a platform desktop package (`dist/desktop`): Windows Inno Setup installer (`.exe`, with the host library, Explorer DLL, and dual-mode shell integration — HKCU classic COM by default or Sparse Package, with optional Authenticode signing), or Linux tarball (installers + Nautilus 43+/Dolphin/Nemo/Thunar integration) and `.deb` (when `dpkg-deb` is available; system-wide Nautilus 43+/Dolphin/Nemo integration, without Thunar); verifies the relocated host ([`package.mjs`](package.mjs)). |
| `make desktop-preview DESKTOP_CARGO_ARGS='--features motion-profile'` | Writes CPU `layout`/`prepaint`/`paint`, presentation-interval, and share-phase CSV samples (not GPU completion timing) to `windshare-motion-<pid>.csv` in the OS temp dir or `WINDSHARE_MOTION_PROFILE` ([`profiling/mod.rs`](crates/windshare-desktop/src/profiling/mod.rs)). |
| `make desktop-check`, `make sloc` | Runs Rust formatting, Clippy, desktop/host ABI tests, build checks, and source-size limits. |

## Windows installation

Windows packaging requires the Windows SDK (`rc`, `mt`; `signtool` when signing; plus `makepri` for Sparse Package builds and `makeappx` for signed Sparse Package builds) and Inno Setup 6.5+ (`ISCC.exe`) for `.exe` installers. Ordinary `cargo build` embeds the Windows icon and version metadata via `rc.exe` and needs no signing or registration.

- For releases set `WINDSHARE_INSTALL_CHANNEL=release` and `WINDSHARE_RELEASE_VERSION=vX.Y.Z`. Local builds can use `WINDSHARE_PACKAGE_VERSION=X.Y.Z.0` instead of a release tag. Choose the registration mode below and run `node desktop/package.mjs release`.
- **Classic** uses `WINDSHARE_WINDOWS_REGISTRATION_MODE=classic` for per-user Explorer integration. Signing with `WINDSHARE_SIGNING_THUMBPRINT` is optional.
- **Signed Sparse Package** uses `WINDSHARE_WINDOWS_REGISTRATION_MODE=sparse-msix`, `WINDSHARE_PACKAGE_PUBLISHER` and `WINDSHARE_SIGNING_THUMBPRINT` for a Windows-trusted certificate. This enables top-level Windows 11 Explorer and Windows Share integration.
- **Development**: `make desktop-package` defaults to `classic` HKCU COM registration (works on Windows 10/11 without Developer Mode or certificates; optionally set `WINDSHARE_SIGNING_THUMBPRINT` to test Authenticode-signed classic builds, and use `WINDSHARE_PACKAGE_VERSION` rather than `WINDSHARE_RELEASE_*` to pin a development version). Set `WINDSHARE_WINDOWS_REGISTRATION_MODE=sparse-msix` to build an unsigned development Sparse Package `.exe` that registers `identity/AppxManifest.xml` directly under Windows 11 Developer Mode (or also pass paired `WINDSHARE_PACKAGE_PUBLISHER` + `WINDSHARE_SIGNING_THUMBPRINT` to test a signed `identity.msix` development build).
- **Windows identity** stays with the installed `windshare.exe`. It loads the selected `windshare_desktop.dll` and its sibling Go host in-process, keeping path-based firewall rules applicable across repairs and upgrades. Explorer dispatches directly to that executable. Shortcuts share the channel's AppUserModelID or the registered sparse package ID.
- **Upgrades and repairs** stage a fresh directory under `versions`. After host verification, `windshare-active` selects the runtime and Explorer icon. Setup recovers interrupted changes from `windshare-pending` and tracks the Explorer provider in `windshare-integration`. A missing Classic record can be recovered from a matching command and DLL in an owned generation. A later install or uninstall retries cleanup of mapped DLLs.
- **Removal** waits for Desktop to exit. Uninstalling from Windows Settings keeps personal settings and SuperShare activation. Reinstalling the same channel under the same Windows user reuses the original expiration date.

For unattended installation, `/DIR="D:\Apps\WindShare Desktop"` selects a dedicated folder. `/MERGETASKS="!contextmenu"` disables Explorer integration. The desktop shortcut is opt-in. Upgrades respect manual deletion. Use `/MERGETASKS="desktopicon"` to create it or `/MERGETASKS="!desktopicon"` to remove an installer-managed icon. The installer follows the Windows display language (English or Simplified Chinese).

Rerun Setup to repair a damaged installation. Setup returns `0` once the app is published, `20` if activation fails, or `21` if recovery is also incomplete. For a successful install, `/LOG` reports `desktop_completed` with `outcome=success` or `outcome=partial`. A `desktop_integration_warning` identifies unavailable sharing commands. Other failures retain Inno Setup's native exit codes. Old extensions awaiting cleanup do not block success.

Setup keeps the latest failure or integration warning in `%TEMP%\WindShare.Desktop-last-failure.log` or `%TEMP%\WindShare.Desktop.Development-last-failure.log`. `win32` identifies a Windows error and `child_exit` a child process exit code. `recovery_` fields describe a separate recovery failure. Match `operation` to a detailed `/LOG` trace, which may contain personal paths.

Release and development builds use separate directories under `%LOCALAPPDATA%\Programs` (`WindShare Desktop` and `WindShare Desktop Dev`), Inno Setup AppIds, COM CLSIDs, package names, and instance scopes. The [standalone CLI](../docs/installation.md#release-archives) shares account and relay settings. Older clients reject unknown fields, so update both clients when the configuration format changes. Official network provisioning remains a separate [release dependency](../deploy/network/README.md).

## Linux installation

`make desktop-package` produces a tarball (`install.sh` / `uninstall.sh`) and, when `dpkg-deb` is installed, a `.deb` package.

- System install (`.deb` or `sudo ./install.sh --system`): installs binaries under `/usr/lib/windshare` (or `windshare-dev`), top-level GNOME Files (Nautilus 43+) extension (`libwindshare-nautilus.so` symlinked into `nautilus/extensions-4`, `libnautilus-extension-4`), KDE Dolphin top-level Service Menu (Plasma 5 & 6), Cinnamon Nemo Action, desktop entry, and `hicolor` icons; does not configure XFCE Thunar (use current-user `./install.sh` for Thunar or older Nautilus). If Nautilus 43+ is already running, restart it with `nautilus -q` to pick up the extension; uninstall any prior `--user` install first so `~/.local/share` does not shadow `/usr/share`.
- Current-user install (`./install.sh`): installs under `~/.local/lib/windshare/<channel>` with KDE Dolphin Service Menu, Cinnamon Nemo Action, XFCE Thunar Custom Action (preserving system defaults from `/etc/xdg/Thunar/uca.xml`), and a GNOME Nautilus Script fallback (under **Scripts**, including GNOME 42 and earlier) when no system Nautilus extension is installed.
- Remove: uninstall the `.deb` or run the installed `uninstall.sh`. Saved configuration under `~/.config/windshare` remains. The per-user Linux uninstaller clears that channel’s SuperShare activation.

## Behavior

- **Native file-manager entry points**: Windows Explorer (**Share with WindShare**) and Windows Share Target, plus Linux GNOME Nautilus, KDE Dolphin, Cinnamon Nemo, and XFCE Thunar, all submit the complete file/folder selection to a single application instance per channel (logon-session-scoped Named Pipe on Windows; `(uid, channel)`-scoped `flock` + `SO_PEERCRED` Unix domain socket with a graphical-session guard on Linux, forwarding `XDG_ACTIVATION_TOKEN` for Wayland foregrounding). A new share restores the window, dismisses quit prompts (and cancels open pickers on Windows, or supersedes their result on Linux), and keeps previous tasks running.
- **Sharing**: Native pickers and drag-and-drop submit mixed files and folders as one share without scanning descendants or copying sources; the UI displays selected-root names, types, and known file sizes while directory totals remain unknown. The home spirit floats and responds to the pointer and clicks. Shares use the Whirl entrance by default; Preferences also offers the original Paper entrance. Each run keeps its selected entrance while waiting for relay admission; the system's reduced-motion preference skips decorative transitions. `My shares` provides search, filter, and grid/list views, retaining preparing, live, and finished tasks across navigation and control reconnects; `Stop sharing` ends a share permanently, and `Share again` starts a new task from the retained selection.
- **Sharing network**: Preferences shows the current relay selection and official relay account. Automatic selection supplements enabled custom relays with the built-in network. Choose **Custom relays only** to limit sharing to your selection. From **Choose relays**, add a relay or change the receiver website. Account-enabled services offer **Sign in to this service**. Match the device code in your browser to authorize this relay. Node owners can still pair through the management console. A blocked share can retry with saved settings.
- **Official relay account**: First use sets up the account on this device. Set a username and password to use its allowance on another device, or sign in to an existing account for new shares. In **View account**, set a nickname once every 30 days or verify a new email address.
- **Preferences and navigation**: Persists appearance (`system`, `light`, `dark`), language (`system`, `en`, `zh-CN`), share animation (`whirl`, `paper`), and notifications (`enabled`, `disabled`) under `windshare/desktop/` in the OS config directory; `--preview` also toggles transfer details. `Ctrl+N` starts a new share, `Ctrl+K` searches shares, `Esc` closes overlays, and controls support `Tab` and `Enter`/`Space`.
- **SuperShare**: Clicking the top-left logo opens `SuperShare` with local payment confirmation and online code redemption. At build time, `WINDSHARE_SUPERSHARE_ORIGIN` overrides the default HTTPS origin (`https://donate.ourworld.top`). An empty value disables redemption. Default runs persist activation under `windshare/desktop/<channel>/supershare` in the local app data directory (1-month activations expire locally after 30 days). `--preview` keeps SuperShare in memory and adds local redemption fixtures (`SUPER-PREVIEW` succeeds, `OFFLINE-PREVIEW` shows a connection error, other codes fail; see [`supershare/state.rs`](crates/windshare-desktop/src/supershare/state.rs)).
- **Preview (`--preview`)**: `--share-delay-ms=<ms>` adjusts simulated share latency with local fixtures and no network or payment requests.
- **Logs and shutdown**: Rotating desktop and host logs write asynchronously via bounded queues under `WindShare/logs` in the OS cache directory ([`logging/`](crates/windshare-desktop/src/logging/), [`diaglog/`](../internal/diaglog/)); unavailable log storage does not prevent sharing. [Desktop diagnostics](../docs/diagnostics.md#desktop-diagnostics) covers browser and sender capture. `WINDSHARE_TRACE=1` arms sender trace at launch and `RUST_LOG` controls Rust traces. Closing with unfinished shares or setup prompts to keep running or stop shares and quit, joining the engine off the UI thread.

## Code

| Crate / package | Role |
|---|---|
| [`crates/windshare-desktop`](crates/windshare-desktop/) | GPUI shell, pages, `live/` engine bridge, animations, localization, preferences, logging, and profiling (`motion-profile`) |
| [`crates/windshare-host`](crates/windshare-host/) | C ABI loader (loads the sibling Go library), reconnecting loopback WebSocket client, and coalesced task model waking GPUI on changes |
| [`crates/windshare-activation`](crates/windshare-activation/) | Native share intents, single-instance election/IPC (Windows logon-session Named Pipe and Linux `(uid, channel)` Unix domain socket with graphical-session guard + Wayland `xdg-activation-v1`), cancellable Windows picker and Windows Share acquisition |
| [`crates/windshare-shell`](crates/windshare-shell/) | Native file-manager shell extensions (Windows Explorer COM command and Linux `libnautilus-extension-4` menu provider) capturing complete selections and handing off to the dispatcher |
| [`crates/windshare-ui`](crates/windshare-ui/) | Owned tokens, primitives, native IME input, QR rendering, and Manrope font ([OFL](crates/windshare-ui/assets/fonts/OFL.txt)); Windows Chinese text uses Microsoft YaHei UI |
| [`cmd/windshare-host`](../cmd/windshare-host/), [`host/desktop`](../host/desktop/) | Go `c-shared` lifecycle ABI, engine ownership, and control server pushing coalesced snapshots (with active-work refresh fallback) |

[`Cargo.toml`](Cargo.toml) pins GPUI dependencies and optimizes GPUI crates in `dev` builds while keeping application crates unoptimized.

## Design

See [`docs/ui-design.md`](../docs/ui-design.md).
