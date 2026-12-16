<p align="center">
  <img src="web/public/brand/windshare.svg" alt="WindShare" width="84" />
</p>

<h1 align="center">WindShare</h1>

<p align="center">
  End-to-end encrypted, instant file and folder sharing — no cloud upload required.
</p>

<p align="center">
  <a href="https://ws.ourworld.top">Website</a> ·
  <a href="https://github.com/WindShare/windshare/releases">Releases</a> ·
  <a href="docs/installation.md">Install</a> ·
  <a href="#self-hosting">Self-Host</a> ·
  <a href="docs/cli.md">CLI</a> ·
  <a href="docs/protocol.md">Protocol</a> ·
  <a href="README.zh-CN.md">简体中文</a>
</p>

---

WindShare lets you share local files and folders straight from your device. Select what you want to share, send the link, and let anyone browse, preview, and download in their browser, without waiting for cloud uploads or a full directory scan.

<p align="center">
  <img src="docs/assets/one-click-share.svg" alt="Drag to select files and folders, then right-click and choose Share with WindShare. One link opens the entire selection in a browser." width="100%" />
</p>

## Highlights

- **Instant links, no pre-upload** — Directories are scanned lazily and file ranges are served on demand while the sender stays online.
- **End-to-end encrypted** — File contents, names, sizes, and signaling are encrypted end-to-end (AES-256-GCM, Ed25519, X25519). Read keys stay in the URL fragment (`#…`); relays only forward opaque frames.
- **Zero-install browser receiver** — Recipients open the link in a browser to browse folders, preview media, and download files or directories with pause and resume.
- **P2P first, seamless fallback** — Uses direct WebRTC connections whenever possible and falls back to encrypted relays or TURN automatically.
- **Open and self-hostable** — Run your own relay on Cloudflare Workers or a Linux server.

## Quick Start

### Install

- **Desktop app** (Windows, macOS, Linux): download an installer or package from [GitHub Releases](https://github.com/WindShare/windshare/releases).
- **CLI (`wind`)**:

```sh
# macOS / Linux
curl -fsSL https://ws.ourworld.top/get-wind.sh | sh

# Homebrew (macOS / Linux)
brew install windshare/tap/wind
```

See [docs/installation.md](docs/installation.md) for Windows CLI installation, checksum verification, and building from source.

### Share & Receive

```sh
# Share one or more files and folders
wind share ./photos ./report.pdf

# Open the generated link in a browser, or download via CLI
wind get "<link>" -o ./downloads
```

See [docs/cli.md](docs/cli.md) for relay configuration, `--split-key`, selective downloads (`--only`), and `wind resume`.

## Self-Hosting

> [!IMPORTANT]
> **Official server availability is not guaranteed.** WindShare is an open-source project maintained by the author out of passion — it is not realistic to subsidize the official servers forever. If maintenance becomes unsustainable or the author faces life changes such as unemployment, the official servers may go offline or become unreachable. Deploying your own free Cloudflare Workers instance is a safer, more reliable, and better long-term choice.

- **Cloudflare Workers** — Fork the repo, configure your Cloudflare secrets in GitHub Actions, and deploy a private relay, web receiver, admin console, and optional managed TURN on Cloudflare's free tier — no server or local build required. See [Cloudflare deployment](docs/deploy/cloudflare-relay.md) and the [API token guide (中文)](docs/deploy/cloudflare-api-token.zh-CN.md).
- **Linux server** — Run the native `wsrelay` node via Docker Compose (with Caddy HTTPS and STUN) or as a standalone binary from [GitHub Releases](https://github.com/WindShare/windshare/releases). See [wsrelay deployment](scripts/deploy/wsrelay/README.md) and [native relay operation](relay-rust/crates/relay-native/README.md).

## Repository Layout

| Path | Description |
|---|---|
| [`core/`](core/README.md) | Network-free protocol, crypto, catalog, content, and session runtime (Go) |
| `engine/`, `connectivity/`, `transport/`, `osfs/` | Application runtime, WebRTC/relay transports, and native filesystem I/O (Go) |
| `cmd/wind/` | CLI client ([CLI docs](docs/cli.md)) |
| [`desktop/`](desktop/README.md) | Native GPUI desktop app (Rust + Go host ABI) |
| [`web/`](web/README.md) | Landing portal and browser receiver (React + TypeScript) |
| `relay-rust/`, [`consoles/`](consoles/README.md) | Native & Cloudflare relays, network authority, and management consoles (Rust + TypeScript) |

## Development

See [Build from source](docs/installation.md#build-from-source) and [Validation](docs/validation.md) for prerequisites and full gate details.

```sh
make check        # Fast local check (Rust, Desktop, Go short tests, Web & Consoles)
make ci-parallel  # Full local CI gate suite
```

## Documentation

- [Installation](docs/installation.md) — Desktop installers, CLI setup, and building from source
- [CLI Reference](docs/cli.md) — Sharing, downloading, resume, and relay/TURN configuration
- [Browser Downloads](docs/browser-downloads.md) — Save modes, pause/resume, and recovery
- [Protocol Overview](docs/protocol.md) — Suite `0x02` links, sessions, and content model
- [Threat Model (中文)](docs/威胁模型.md) — Trust boundaries and security guarantees
- [Validation & CI](docs/validation.md) — Local gates and CI workflows

## License

Licensed under [AGPL-3.0-or-later](LICENSE). See [NOTICE](NOTICE) for details.
