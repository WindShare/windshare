# Install WindShare

Official desktop builds check GitHub daily and retry after an hour if a check fails. Open **About WindShare** to check manually, disable automatic checks, or visit [GitHub Releases](https://github.com/WindShare/windshare/releases) to download and install an update yourself.

For 64-bit Intel or AMD processors (`amd64` or `x86_64`), choose `x64`. Older client packages use `amd64` in the filename. In the commands below, use the exact name of the file you downloaded.

## Windows desktop installer

Download `windshare-desktop-vX.Y.Z-windows-x64.exe` from GitHub Releases, verify it against `SHA256SUMS`, and run the installer.

- Installs under `%LOCALAPPDATA%\Programs\WindShare Desktop` for the current user. Use **Location** to choose an empty folder on another drive. Updates reuse your folder.
- Setup preselects **Add missing firewall rules** for installs, updates and repairs. It adds an all-network inbound rule for TCP or UDP only if this `windshare.exe` has no applicable rule for that protocol. You can uncheck the option or decline administrator permission and still install Desktop.
- When uninstalling, you can remove this installation’s rules with administrator permission. Silent installs and uninstalls leave rules unchanged.
- For manual cleanup, open [Windows Firewall](https://learn.microsoft.com/en-us/windows/security/operating-system-security/network-security/windows-firewall/tools) (`wf.msc`) → **Inbound Rules**. Delete only **WindShare direct connections** entries for this installation’s `windshare.exe` path.
- Install the [CLI](#release-archives) separately. Both apps share account and relay settings by default. Updating or uninstalling Desktop leaves the CLI and PATH intact.
- On x64 Windows, Classic enables **Share with WindShare** for files, folders, and mixed selections by default. Find it in the right-click menu on Windows 10 or under **Show more options** on Windows 11.
- On Windows 11 Arm64, the x64 installer keeps an existing native menu but can't add one. You can always drag files or folders into WindShare.
- Signed Sparse Package builds provide the Windows 11 top-level menu and Windows Share.
- Run the same installer to repair Desktop without losing settings or SuperShare activation. If the installed version is newer or cannot be verified, release installers require `/ALLOWDOWNGRADE=1` to replace it.
- If the installation folder was deleted and its parent is still available, confirm reinstallation at the same path.
- If the drive is missing, reconnect it to update. If it is permanently lost, choose a new empty folder and confirm replacement. Setup leaves the original folder untouched.
- For unattended recovery, specify the destination explicitly with `/REPLACEUNAVAILABLE=1 /DIR="D:\Apps\WindShare Desktop"`.
- If Explorer registration fails, Setup keeps the previous menu when possible. You can start WindShare immediately and rerun Setup to retry.
- Uninstall from Windows Settings (**Installed apps**). Personal settings and SuperShare activation stay on this device. Reinstall the same channel under the same Windows user to keep the remaining activation time.

## macOS desktop (macOS 13+)

If you installed the release app with `install.sh`, [follow the migration steps](../desktop/README.md#switching-to-a-dmg) before copying **WindShare**. **WindShare Dev** can stay installed. The two apps share preferences and have separate SuperShare activations.

1. In **Apple menu → About This Mac**, check the chip or processor. Download `windshare-desktop-vX.Y.Z-darwin-arm64.dmg` for Apple Silicon or `windshare-desktop-vX.Y.Z-darwin-x64.dmg` for Intel from [GitHub Releases](https://github.com/WindShare/windshare/releases). The `-unnotarized.dmg` suffix marks builds without Apple notarization.
2. Verify the image against `SHA256SUMS`, open it, drag **WindShare** to **Applications**, then eject the image. Launch WindShare from Applications.
3. If macOS cannot verify the developer on first launch, confirm the source and checksum before using **System Settings → Privacy & Security → Open Anyway**. See [Apple’s guidance](https://support.apple.com/102445).

To update a DMG installation, quit WindShare and replace the app in Applications. To uninstall, quit and move it to Trash. Both preserve your settings and any remaining SuperShare activation for the same macOS user and channel.

The DMG installs no `windshare` launcher. To open a folder in the app from Terminal, run `open -a WindShare ./MyFolder`. The [`wind` CLI](#macos-and-linux-quick-install) installs separately.

## Linux desktop packages

Download the package for your architecture (`x64` or `arm64`, built on Ubuntu 22.04 / glibc 2.35 for Ubuntu 22.04+, Debian 12+, and newer distributions) from GitHub Releases and verify it against `SHA256SUMS`:

- Debian / Ubuntu `.deb`: `windshare-desktop-vX.Y.Z-linux-x64.deb` or `windshare-desktop-vX.Y.Z-linux-arm64.deb`
- Generic `.tar.gz` archive: `windshare-desktop-vX.Y.Z-linux-x64.tar.gz` or `windshare-desktop-vX.Y.Z-linux-arm64.tar.gz`

```sh
# Debian / Ubuntu system install (top-level GNOME Nautilus 43+, KDE Dolphin, Cinnamon Nemo)
sudo apt install ./windshare-desktop-vX.Y.Z-linux-x64.deb
```

```sh
# Tarball install (current user, including XFCE Thunar and Nautilus Scripts fallback)
tar -xzf windshare-desktop-vX.Y.Z-linux-x64.tar.gz
cd windshare-desktop && ./install.sh

# Or system-wide from the tarball
sudo ./install.sh --system
```

- If GNOME Files (Nautilus 43+) is already running after a `.deb` or `--system` install, run `nautilus -q` to load the new context menu. Uninstall any prior `--user` install before switching to a system install so `~/.local/share` does not shadow `/usr/share`.
- Remove a `.deb` with `sudo apt remove windshare-desktop`. For tarballs, run the installed `uninstall.sh` (`sudo /usr/lib/windshare/uninstall.sh --system` or `~/.local/lib/windshare/release/uninstall.sh --user`).

## macOS and Linux (quick install)

Download, SHA-256 verify against `SHA256SUMS`, install `wind` into `~/.local/bin`, and add it to your shell `PATH`:

```sh
# Official global / mainland China entry
curl -fsSL https://ws.ourworld.top/get-wind.sh | sh

# Or directly from GitHub
curl -fsSL https://raw.githubusercontent.com/WindShare/windshare/main/scripts/install/get-wind.sh | sh
```

Pass `--version vX.Y.Z`, `--dir <path>`, `--base-url <mirror>`, or `--no-modify-path` via `sh -s -- ...` to pin a release, change the install directory, use a download mirror, or leave shell profiles untouched.
Refresh saved copies of `get-wind.sh` to install `windshare-cli-*` releases. The current script also recognizes older `windshare-v*` archives.

macOS and Linux users can also install and upgrade via Homebrew:

```sh
brew install windshare/tap/wind
```

## Release archives

Download the CLI archive for your platform from GitHub Releases and verify it against `SHA256SUMS` (`sha256sum -c --ignore-missing SHA256SUMS` on Linux or `shasum -a 256 -c --ignore-missing SHA256SUMS` on macOS):

- macOS: `windshare-cli-vX.Y.Z-darwin-arm64.tar.gz` (Apple Silicon) or `windshare-cli-vX.Y.Z-darwin-x64.tar.gz` (Intel)
- Linux: `windshare-cli-vX.Y.Z-linux-x64.tar.gz` or `windshare-cli-vX.Y.Z-linux-arm64.tar.gz`
- Windows: `windshare-cli-vX.Y.Z-windows-x64.zip` or `windshare-cli-vX.Y.Z-windows-arm64.zip`

Extract the archive and run its installer:

```powershell
# Windows, PowerShell 7
./scripts/install/windows/install.ps1
```

```sh
# macOS / Linux (optional argument: destination directory)
bash scripts/install/install.sh ~/.local/bin
```

If macOS Gatekeeper blocks a manually downloaded browser archive before notarized builds are enabled, clear the quarantine attribute (`xattr -d com.apple.quarantine ~/.local/bin/wind`) or use the `curl` / Homebrew installer above.

The standalone Linux relay server is published separately as `wsrelay-vX.Y.Z-linux-amd64.tar.gz` and `wsrelay-vX.Y.Z-linux-arm64.tar.gz` (Windows relay builds are source-only). For server operation see [wsrelay deployment](../scripts/deploy/wsrelay/README.md). The source bundle contains its deployment scripts and templates.

## Network diagnostics

```sh
wind doctor network          # Local interface, route and firewall evidence
wind doctor network --probe  # Also check sockets, STUN and relay WebSocket upgrades
```

On Windows, Linux and macOS the default check stays local and never elevates.
Linux reports UFW and firewalld state when readable. Missing tools or permission
do not establish whether incoming traffic is allowed.

`--probe` opens temporary UDP/TCP sockets. The OS may prompt about listening.
The probe can contact public STUN services in either relay mode. Selected mode
uses the local signed directory and built-in STUN fallbacks, and checks only
enabled saved relays. Automatic mode may refresh the directory in memory and
also checks the first group of official relays. Neither mode probes community
or standby nodes. The diagnostic has a 12-second budget.

The WebSocket handshake sends the configured relay path and query, without
adding account credentials. The probe creates no share or gateway mapping.
A successful handshake leaves sharing authorization and peer reachability
untested. Use `-v` during a transfer to check the actual path to a peer.
Automatic mode allows direct and relay traffic in parallel.

Use `--redact` before sharing text or JSON. It hides IPs, interface names,
probe targets, executable paths, rule details and raw Windows errors.
`--json` reports `network.relay_scope` and per-check results on stdout.
Relay checks distinguish proxy responses (`proxy_status`) from relay responses
(`http_status`). For `proxy_dns_failed`, check the proxy hostname and DNS settings.
For `proxy_auth`, check your proxy credentials and authentication method.
Relay paths and queries are always omitted. `profile_number` counts from 1
in `wind relay list` order, including disabled entries.

Exit 0 means inspection completed. Probes may still fail or be skipped.
Output errors, `network.checks[].status` of `error` and top-level Windows
`inspection_error` or `preference_error` fail the command.

## Windows CLI network setup

```powershell
wind doctor network            # Includes this executable's inbound rules
wind setup network             # Restore this executable's default UDP/TCP rules
wind setup network --skip      # Stop reminders and leave firewall rules unchanged
wind setup network --remove    # Remove this executable's WindShare rules
```

CLI setup replaces custom restrictions on this executable’s WindShare rules.
The defaults allow all ports and remote addresses on domain, private, and public
networks. Only the rule writer requests administrator permission. Diagnostics
inspect executable-specific rules and active profiles, excluding global rules.
A successful write cannot guarantee a direct connection.

The Windows CLI installer defaults to `%LOCALAPPDATA%\Programs\WindShare`.
Add that directory to your user PATH to run `wind` from any terminal.
The installer uses the same network commands. Choices live in
`%LOCALAPPDATA%/WindShare/network-preference.json`. Successful setup records the
canonical executable path; moving the executable offers setup again. Skip persists
across paths, and cancelling UAC preserves the previous choice.

Daily P2P-capable `share/get` tasks read only this local record, without PowerShell
or blocking prompts; `relay-only` skips the read. Rule or organization-policy changes
require explicit diagnosis. Neither setup nor skipping changes connectivity mode.

Unattended installation skips optional setup without saving a choice. Scripts never
prompt or open UAC: explicitly run `wind setup network --non-interactive` from an
administrator terminal when needed. `--json` writes diagnostic results to stdout.
Installer `-Firewall Configure` and `-Firewall Skip` explicitly select an action;
`-Uninstall` with the same `-Destination` removes only its owned rules and executable.
Automatic firewall configuration is Windows-only.

## Build from source

Clone the intended commit or release tag, or extract the release's `windshare-vX.Y.Z-source.zip`.
Both contain the pinned Pion sources, patches, licenses and provenance required
by the root module's local replacements. With Go installed, use the same installer
above; the root `go.mod` selects source installation, which verifies the pinned source
and builds `wind` even if a previous build left an executable beside it. Verification
or build failure stops installation. The server uses Rust stable and a C compiler
(for bundled SQLite). Build it separately:

```sh
cd relay-rust
rustup run stable cargo build --locked --release -p windshare-relay-native --bin relay-native
```

The executable is `.target/release/relay-native` (`.exe` on Windows). Standalone
`wsrelay-vX.Y.Z-linux-{amd64,arm64}.tar.gz` archives ship this Rust executable as `wsrelay`;
see its `--help` and the deployment guide.

Run source commands with `GOWORK=off`. Other Go dependencies are downloaded through
the usual Go module mechanism. `go install github.com/windshare/windshare/cmd/wind@version`
and canonical Go proxy source ZIPs are unsupported because they cannot carry the
nested local replacements. Use the complete clone/source bundle or binary release.
