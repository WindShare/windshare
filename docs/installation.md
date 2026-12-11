# Install WindShare

## Windows desktop installer

Download `windshare-desktop-vX.Y.Z-windows-amd64.exe` from GitHub Releases, verify it against `SHA256SUMS`, and run the installer.

- Installs per-user under `%LOCALAPPDATA%\Programs\WindShare` without administrator privileges (sharing the canonical CLI location so WindShare Desktop upgrades and takes over `wind.exe` in place without `PATH` shadowing).
- Bundles both the desktop app (`windshare.exe`) and the `wind` CLI (`wind.exe`, optionally added to your user `PATH`).
- Registers File Explorer context menu integration (**Share with WindShare**) for files, folders, and mixed selections; classic releases use per-user Explorer command registration (under **Show more options** on Windows 11, top-level on Windows 10), while signed Sparse Package releases register Windows 11 top-level Explorer and Windows Share integration.
- Uninstall from Windows Settings (**Installed apps**); saved sharing configuration is retained.

## macOS and Linux (quick install)

Download, SHA-256 verify against `SHA256SUMS`, install `wind` into `~/.local/bin`, and add it to your shell `PATH`:

```sh
# Official global / mainland China entry
curl -fsSL https://ws.ourworld.top/get-wind.sh | sh

# Or directly from GitHub
curl -fsSL https://raw.githubusercontent.com/WindShare/windshare/main/scripts/install/get-wind.sh | sh
```

Pass `--version vX.Y.Z`, `--dir <path>`, `--base-url <mirror>`, or `--no-modify-path` via `sh -s -- ...` to pin a release, change the install directory, use a download mirror, or leave shell profiles untouched.
macOS and Linux users can also install and upgrade via Homebrew:

```sh
brew install windshare/tap/wind
```

## Release archives

Download the CLI archive for your platform from GitHub Releases and verify it against `SHA256SUMS` (`sha256sum -c --ignore-missing SHA256SUMS` on Linux or `shasum -a 256 -c --ignore-missing SHA256SUMS` on macOS):

- macOS: `windshare-vX.Y.Z-darwin-arm64.tar.gz` (Apple Silicon) or `windshare-vX.Y.Z-darwin-amd64.tar.gz` (Intel)
- Linux: `windshare-vX.Y.Z-linux-amd64.tar.gz` or `windshare-vX.Y.Z-linux-arm64.tar.gz`
- Windows: `windshare-vX.Y.Z-windows-amd64.zip` or `windshare-vX.Y.Z-windows-arm64.zip`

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

## Windows first setup

```powershell
wind doctor network            # Inspect this executable's inbound rules; never elevates
wind setup network             # Configure this executable's UDP/TCP rules
wind setup network --skip      # Stop reminders; leave firewall rules unchanged
```

Rules cover domain, private, and public networks, all ports and remote addresses.
Only the short-lived rule writer requests administrator permission; transfers stay
at their original privilege level. Explicit diagnostics inspect executable-specific
rules and active profile settings. Global rules are excluded; a present rule does
not prove effective permission or a direct connection.

The standalone CLI installer (`scripts/install/windows/install.ps1`) uses these same commands (the desktop `.exe` installer leaves Windows Firewall unchanged; run `wind setup network` if you want inbound firewall rules configured for `wind.exe`). Choices live in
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
When WindShare Desktop is installed in `-Destination`, `install.ps1` refuses to overwrite or remove the desktop-managed `wind.exe` (manage it via WindShare Desktop / Windows Settings, or pass a separate `-Destination`).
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
