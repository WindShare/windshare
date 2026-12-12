# WindShare desktop

> This page outlines the desktop application's shape and vocabulary. The code under [`crates/`](crates/) and [`host/desktop/`](../host/desktop/) is the source of truth for specifics.

Native GPUI client (`windshare`) that shares local files and folders through the Go engine and saved CLI settings (`WINDSHARE_CONFIG_FILE`). Default runs and `--preview` share one UI: default runs enable `Share files`, `My shares`, `Preferences`, and `SuperShare` (via the top-left logo), while `--preview` also unlocks sample `Receive files`, `Transfers`, `Components`, and in-memory SuperShare redemption fixtures.

## Build and run

From the repository root, with stable Rust, Go, Node.js, a C compiler, and GPUI prerequisites (Windows: MSVC target, Visual Studio C++ build tools, MinGW-w64 GCC on `PATH`, DirectX 11 GPU; macOS: macOS 13+ with Xcode Command Line Tools):

```sh
make desktop
make desktop DESKTOP_ARGS='--compact'
make desktop DESKTOP_ARGS='--live-share <path...>'
make desktop-preview
make desktop-preview DESKTOP_ARGS='--share-delay-ms=<ms>'
```

Make targets build [`cmd/windshare-host`](../cmd/windshare-host/) (`c-shared`) and stage the Go library beside the executable ([`build.mjs`](build.mjs)); the generated C header stays in the build output. Window dimensions and preview defaults live in [`main.rs`](crates/windshare-desktop/src/main.rs).

| Command | Behavior |
|---|---|
| `make desktop-package` | Builds a platform desktop package (`dist/desktop`): Windows signed identity package + Explorer DLL, Linux tarball (installers + Nautilus 43+/Dolphin/Nemo/Thunar integration) and `.deb` (when `dpkg-deb` is available; system-wide Nautilus 43+/Dolphin/Nemo integration, without Thunar), or macOS signed `.app` bundle tarball (installers + Dock/Services/CLI launcher integration); verifies the relocated host ([`package.mjs`](package.mjs)). |
| `make desktop-preview DESKTOP_CARGO_ARGS='--features motion-profile'` | Writes CPU `layout`/`prepaint`/`paint`, presentation-interval, and share-phase CSV samples (not GPU completion timing) to `windshare-motion-<pid>.csv` in the OS temp dir or `WINDSHARE_MOTION_PROFILE` ([`profiling/mod.rs`](crates/windshare-desktop/src/profiling/mod.rs)). |
| `make desktop-check`, `make sloc` | Runs Rust formatting, Clippy, desktop/host ABI tests, build checks, and source-size limits. |

## Windows installation

Windows 11 packaging requires the Windows SDK tools (`mt`, `makepri`, `makeappx`, `signtool`). Ordinary builds need no signing or registration.

- Development: `make desktop-package` signs with a temporary development certificate. On a machine already in Developer Mode, run `powershell.exe -File install.ps1 -DevelopmentRegistration` from the extracted archive.
- Release: set `WINDSHARE_INSTALL_CHANNEL=release`, `WINDSHARE_PACKAGE_PUBLISHER`, `WINDSHARE_PACKAGE_VERSION` (four components), and `WINDSHARE_SIGNING_THUMBPRINT` before packaging. The signing certificate must match the publisher and be trusted by Windows. Run `powershell.exe -File install.ps1`.
- Remove: run the installed `uninstall.ps1`. Updates and removal wait for active app/shell ownership to end; `-WaitTimeoutSeconds` bounds the wait. Saved configuration remains.

Installation keeps binaries, visual assets and `resources.pri` together in immutable version directories under `%LOCALAPPDATA%/Programs/WindShare/<channel>`. Development and release have distinct package, COM and instance identities. Official network provisioning remains a separate [release dependency](../deploy/network/README.md).

## Linux installation

`make desktop-package` produces a tarball (`install.sh` / `uninstall.sh`) and, when `dpkg-deb` is installed, a `.deb` package.

- System install (`.deb` or `sudo ./install.sh --system`): installs binaries under `/usr/lib/windshare` (or `windshare-dev`), top-level GNOME Files (Nautilus 43+) extension (`libwindshare-nautilus.so` symlinked into `nautilus/extensions-4`, `libnautilus-extension-4`), KDE Dolphin top-level Service Menu (Plasma 5 & 6), Cinnamon Nemo Action, desktop entry, and `hicolor` icons; does not configure XFCE Thunar (use current-user `./install.sh` for Thunar or older Nautilus). If Nautilus 43+ is already running, restart it with `nautilus -q` to pick up the extension; uninstall any prior `--user` install first so `~/.local/share` does not shadow `/usr/share`.
- Current-user install (`./install.sh`): installs under `~/.local/lib/windshare/<channel>` with KDE Dolphin Service Menu, Cinnamon Nemo Action, XFCE Thunar Custom Action (preserving system defaults from `/etc/xdg/Thunar/uca.xml`), and a GNOME Nautilus Script fallback (under **Scripts**, including GNOME 42 and earlier) when no system Nautilus extension is installed.
- Remove: uninstall the `.deb` or run the installed `uninstall.sh`. Saved configuration under `~/.config/windshare` remains.

## macOS installation

`make desktop-package` requires macOS 13.0+ and Xcode Command Line Tools (`install_name_tool`, `iconutil`, `plutil`, `codesign`), and produces a tarball containing `WindShare.app` (or `WindShare Dev.app`), `install.sh`, and `uninstall.sh`. Bundles are signed inside-out ad-hoc (`-`) by default, or with hardened runtime and timestamp when `WINDSHARE_MACOS_SIGN_IDENTITY` is set (`WINDSHARE_INSTALL_CHANNEL=release` requires `WINDSHARE_PACKAGE_VERSION`).

- Run `./install.sh` for `~/Applications` and `~/.local/bin`, or `sudo ./install.sh --system` for `/Applications` and `/usr/local/bin`. Both refresh Finder Services and warn about another installation of the same channel.
- Re-run to upgrade or recover an interrupted install in the same scope. The installer verifies the staged bundle before replacement. If files changed during recovery, it preserves the backups and reports their locations. Move an unrecognized or modified same-name app aside first. A conflicting `windshare` or `windshare-dev` command is kept and only the launcher is skipped.
- For early development installs with `install-meta.sh` and no `receipt`, move the app, its channel directory under `Library/Application Support/windshare/`, and the original WindShare launcher aside once before installing. Leave custom commands, settings and `desktop/` activation data in place.
- Run the installed `uninstall.sh` in `~/Library/Application Support/windshare/<channel>` (system scope uses `/Library` and `sudo`). It removes only matching managed components, including a leftover launcher after the app was trashed. Settings are preserved.

## Behavior

- **Native file-manager entry points**: Windows Explorer (**Share with WindShare**) and Windows Share Target, Linux GNOME Nautilus, KDE Dolphin, Cinnamon Nemo, and XFCE Thunar, and macOS Dock icon drops, explicit `open -a`, and Finder **Services** (**Share with WindShare** / **用 WindShare 分享** via `NSServices`) all submit the complete file/folder selection to a single application instance per channel (logon-session-scoped Named Pipe on Windows; `(uid, channel)`-scoped `flock` + `SO_PEERCRED` Unix domain socket with a graphical-session guard and `XDG_ACTIVATION_TOKEN` forwarding on Linux; `(uid, channel)`-scoped `flock` + `getpeereid` Unix domain socket under `confstr(_CS_DARWIN_USER_TEMP_DIR)` on macOS). A new share restores the window, dismisses quit prompts, and keeps previous tasks running. It cancels open pickers on Windows and supersedes their results on Linux and macOS. The desktop reports invalid selections in place without creating a share or interrupting the current interaction.
- **macOS boundaries**: `CFBundleDocumentTypes` declares `Viewer` + `LSHandlerRank = None` (`public.item`, `public.folder`) so Dock drops and `open -a` work without claiming default openers or appearing in Finder's **Open With** list; a sandboxed Finder **Share** Extension is intentionally omitted until official Developer ID signing and notarization. Installed CLI wrappers and external symlinks use `NSWorkspace` to open the bundle without Launch Services prompts. Startup failures go to stderr without waiting for an app dialog. If macOS needs confirmation, open the app in Finder and retry. The CLI waits up to 30 seconds for the main window to accept the request over IPC, without waiting for connectivity or a share link. Cold starts forward `WINDSHARE_CONFIG_FILE`, `WINDSHARE_TRACE`, `WINDSHARE_MOTION_PROFILE`, and `RUST_LOG`. Direct and unbundled launches elect in place. Evicted cloud placeholders (`SF_DATALESS` and legacy `.icloud` stubs) are rejected or omitted without downloading (best-effort via pre-open `Lstat`).
- **macOS configuration**: Without `WINDSHARE_CONFIG_FILE`, the launcher reuses the running app. An explicit path must match its settings directory and filename, which also identify account and state files. For a different configuration, run `wind share <path...>` independently or quit the app after active tasks finish and retry.
- **Sharing**: Native pickers and drag-and-drop submit mixed files and folders as one share without scanning descendants or copying sources; the UI displays selected-root names, types, and known file sizes while directory totals remain unknown. The home spirit floats and responds to the pointer and clicks. Shares use the Whirl entrance by default; Preferences also offers the original Paper entrance. Each run keeps its selected entrance while waiting for relay admission; the system's reduced-motion preference skips decorative transitions. `My shares` provides search, filter, and grid/list views, retaining preparing, live, and finished tasks across navigation and control reconnects; `Stop sharing` ends a share permanently, and `Share again` starts a new task from the retained selection.
- **Sharing network**: Preferences shows the current relay selection and official relay account. Automatic selection supplements enabled custom relays with the built-in network. Choose **Custom relays only** to limit sharing to your selection. From **Choose relays**, add a relay or change the receiver website. Account-enabled services offer **Sign in to this service**. Match the device code in your browser to authorize this relay. Node owners can still pair through the management console. A blocked share can retry with saved settings.
- **Official relay account**: First use sets up the account on this device. Set a username and password to use its allowance on another device, or sign in to an existing account for new shares. In **View account**, set a nickname once every 30 days or verify a new email address.
- **Preferences and navigation**: Persists appearance (`system`, `light`, `dark`), language (`system`, `en`, `zh-CN`), share animation (`whirl`, `paper`), and notifications (`enabled`, `disabled`) under `windshare/desktop/` in the OS config directory; `--preview` also toggles transfer details. `Ctrl+N` starts a new share, `Ctrl+K` searches shares, `Esc` closes overlays, and controls support `Tab` and `Enter`/`Space`.
- **SuperShare**: Clicking the top-left logo opens `SuperShare` with local payment confirmation and online code redemption. At build time, `WINDSHARE_SUPERSHARE_ORIGIN` overrides the default HTTPS origin (`https://donate.ourworld.top`). An empty value disables redemption. Default runs persist activation under `windshare/desktop/<channel>/supershare` in the local app data directory. One-month activations expire locally after 30 days. Windows and Linux user uninstallers clear activation. On macOS, removing a user installation clears activation only if no system installation of the same channel remains. `--preview` keeps SuperShare in memory and adds local redemption fixtures (`SUPER-PREVIEW` succeeds, `OFFLINE-PREVIEW` shows a connection error, other codes fail; see [`supershare/state.rs`](crates/windshare-desktop/src/supershare/state.rs)).
- **Preview (`--preview`)**: `--share-delay-ms=<ms>` adjusts simulated share latency with local fixtures and no network or payment requests.
- **Logs and shutdown**: Rotating desktop and host logs write asynchronously via bounded queues under `WindShare/logs` in the OS cache directory ([`logging/`](crates/windshare-desktop/src/logging/), [`diaglog/`](../internal/diaglog/)); unavailable log storage does not prevent sharing. [Desktop diagnostics](../docs/diagnostics.md#desktop-diagnostics) covers browser and sender capture. `WINDSHARE_TRACE=1` arms sender trace at launch and `RUST_LOG` controls Rust traces. Closing with unfinished shares or setup prompts to keep running or stop shares and quit, joining the engine off the UI thread.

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
