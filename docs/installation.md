# Install WindShare

Download from [GitHub Releases](https://github.com/WindShare/windshare/releases) and verify against `SHA256SUMS` (`sha256sum -c --ignore-missing SHA256SUMS`, macOS: `shasum -a 256 -c --ignore-missing SHA256SUMS`, Windows: `Get-FileHash <file>`). Client assets use `x64` (64-bit Intel/AMD) and `arm64`. Desktop and CLI install separately and share `windshare/config.json`. Official desktop builds check GitHub daily for updates (**About WindShare**).

## Desktop

### Windows desktop

Run `windshare-desktop-vX.Y.Z-windows-x64.exe` (x64 and Windows 11 Arm64).

- **Location**: Installs per-user under `%LOCALAPPDATA%\Programs\WindShare Desktop` (change via **Location**; updates reuse it). Updating or uninstalling leaves the CLI and `PATH` intact.
- **Firewall**: Optional **Add missing firewall rules** adds inbound TCP/UDP rules for this `windshare.exe` (uncheck or decline UAC to skip; uninstalling offers removal; silent runs leave rules unchanged). Manual cleanup: delete matching **WindShare direct connections** entries in `wf.msc` → **Inbound Rules**.
- **Explorer menu**: Classic adds **Share with WindShare** on x64 (top-level on Windows 10, **Show more options** on Windows 11; not added on Arm64). Signed Sparse Package builds add the Windows 11 top-level menu and Windows Share.
- **Repair & uninstall**: Re-run Setup to repair (`/ALLOWDOWNGRADE=1` forces replacement; `/REPLACEUNAVAILABLE=1 /DIR="<path>"` relocates from a missing drive). Uninstall in **Settings → Installed apps**. Both preserve settings and SuperShare activation for the same user and channel.

### macOS desktop (macOS 13+)

Download `windshare-desktop-vX.Y.Z-darwin-{arm64,x64}.dmg` (`arm64` Apple Silicon, `x64` Intel; `-unnotarized.dmg` marks non-notarized builds).

- **Install**: Open the DMG, drag **WindShare** to **Applications**, eject, and launch. If Gatekeeper blocks first launch, verify the checksum and use **System Settings → Privacy & Security → Open Anyway** ([Apple guide](https://support.apple.com/102445)).
- **Update & uninstall**: Quit WindShare, then replace it in **Applications** or move to **Trash** (preserves settings and SuperShare activation for the same user and channel). **WindShare** and **WindShare Dev** coexist with shared preferences and separate activations.
- **Terminal**: `open -a WindShare ./MyFolder` (no CLI binary is installed).

### Linux desktop

Built on Ubuntu 22.04 (`glibc 2.35+`) for `x64` and `arm64`: `windshare-desktop-vX.Y.Z-linux-{x64,arm64}.{deb,tar.gz}`.

```sh
# Debian / Ubuntu (system-wide: Nautilus 43+, Dolphin, Nemo)
sudo apt install ./windshare-desktop-vX.Y.Z-linux-x64.deb

# Tarball (current user: adds Thunar and Nautilus Scripts; or: sudo ./install.sh --system)
tar -xzf windshare-desktop-vX.Y.Z-linux-x64.tar.gz
cd windshare-desktop && ./install.sh
```

- After `.deb` or `--system`, run `nautilus -q` to reload GNOME Files; uninstall any prior `--user` install first so `~/.local/share` does not shadow `/usr/share`.
- **Uninstall**: `sudo apt remove windshare-desktop`, `sudo /usr/lib/windshare/uninstall.sh --system`, or `~/.local/lib/windshare/release/uninstall.sh --user`.

## CLI

See [CLI Reference](cli.md) for usage.

### Quick install (macOS and Linux)

`get-wind.sh` downloads, verifies `SHA256SUMS`, installs `wind` into `~/.local/bin`, and updates `PATH`:

```sh
# Official global / mainland China mirror
curl -fsSL https://ws.ourworld.top/get-wind.sh | sh

# Direct from GitHub
curl -fsSL https://raw.githubusercontent.com/WindShare/windshare/main/scripts/install/get-wind.sh | sh
```

Pass flags via `sh -s --`: `--version vX.Y.Z`, `--dir <path>`, `--base-url <mirror>`, `--no-modify-path`. Or install via Homebrew: `brew install windshare/tap/wind`.

### Release archives

| Target | Archive |
|---|---|
| Windows CLI | `windshare-cli-vX.Y.Z-windows-{x64,arm64}.zip` |
| macOS CLI | `windshare-cli-vX.Y.Z-darwin-{arm64,x64}.tar.gz` |
| Linux CLI | `windshare-cli-vX.Y.Z-linux-{x64,arm64}.tar.gz` |
| Linux relay | `wsrelay-vX.Y.Z-linux-{amd64,arm64}.tar.gz` |

Extract a CLI archive and run its installer:

```powershell
# Windows (PowerShell 7) -> %LOCALAPPDATA%\Programs\WindShare
./scripts/install/windows/install.ps1
```

```sh
# macOS / Linux (default: ~/.local/bin)
bash scripts/install/install.sh ~/.local/bin
```

- **Windows**: Add `%LOCALAPPDATA%\Programs\WindShare` to `PATH`. Flags: `-Destination <dir>`, `-Firewall Ask|Configure|Skip`, `-Uninstall` (removes the executable and its owned rules at `-Destination`).
- **macOS**: Clear Gatekeeper quarantine with `xattr -d com.apple.quarantine ~/.local/bin/wind`, or use `get-wind.sh` / Homebrew.
- **Relay server**: Windows `wsrelay` is source-only. See [wsrelay deployment](../scripts/deploy/wsrelay/README.md).

## Network diagnostics

```sh
wind doctor network          # Local interfaces, routes, and firewall state (no elevation)
wind doctor network --probe  # Also probe sockets, STUN, and relay WebSockets (12s budget)
```

- `--redact` hides IPs, interfaces, probe targets, paths, rule details, and raw Windows errors before sharing.
- `--json` writes `network.relay_scope` and per-check results to `stdout`, separating proxy errors (`proxy_status`, `proxy_dns_failed`, `proxy_auth`) from relay `http_status`.
- `--probe` checks enabled saved relays (plus the first official group in automatic mode) without authenticating or creating shares. Use `-v` on `wind share`/`get` for actual transfer paths. Exits non-zero on inspection/output errors or check status `error`.

### Windows CLI firewall

```powershell
wind setup network           # Add/restore inbound UDP/TCP rules for this wind.exe (UAC)
wind setup network --skip    # Stop reminders without changing rules
wind setup network --remove  # Remove this wind.exe's WindShare rules
```

Windows-only; applies to this executable across all network profiles and saves choices in `%LOCALAPPDATA%\WindShare\network-preference.json`. For unattended runs, invoke `wind setup network --non-interactive` from an elevated shell (`--json` supported).

## Build from source

Clone the repo (or tag) or extract `windshare-vX.Y.Z-source.zip`—both include pinned Pion sources (`third_party/pion/`) required by `go.mod` (`go install ...@version` is unsupported). Run Go commands with `GOWORK=off`.

- **CLI (`wind`)**: Requires Go. Run `bash scripts/install/install.sh [dir]` (macOS/Linux) or `./scripts/install/windows/install.ps1` (Windows) from the source root to verify pinned dependencies and build `wind`.
- **Relay (`wsrelay`)**: Requires stable Rust and a C compiler (bundled SQLite); outputs `relay-rust/.target/release/relay-native` (`.exe` on Windows; packaged as `wsrelay` on Linux):
  ```sh
  cd relay-rust
  rustup run stable cargo build --locked --release -p windshare-relay-native --bin relay-native
  ```
- **Desktop**: See [desktop/README.md](../desktop/README.md). Local gates: [Validation](validation.md).
