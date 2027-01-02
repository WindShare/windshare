# CLI Reference

`wind` shares local files and folders, downloads by link or pickup code, resumes transfers, and manages relays and accounts. See [installation](installation.md); run `wind help [command [subcommand]]` or `wind version` (`-V`, `--version`) for built-in usage.

- **Streams**: `stdout` carries deliverables (`Link:`, `Bare link:`/`Key:`, pickup codes, `version`, `resume list`/`discard`, `--json`); `stderr` carries progress, prompts, and diagnostics.
- **Exit codes**: `0` OK, `1` runtime/I/O/interrupted, `2` usage/key/link/`--only` error, `3` network/relay error, `4` source changed.

## Share

```sh
wind share <path...> [options]   # alias: wind s
```

Commits selected paths (case-insensitively unique top-level names), registers with active relays, prints `Link: <link>` to `stdout`, and serves ranges on demand until `Ctrl+C` or idle timeout.

| Option | Effect |
|---|---|
| `--relay <url>` | Override saved relays (repeatable) |
| `--configured-relays-only` | Use only enabled saved relays |
| `--front-url <url>` | Override share website base URL |
| `--idle-timeout <duration>` | Stop after inactivity (e.g. `30m`, `6h`; public cap `72h`, configured-only defaults to `0` / unlimited) |
| `--block-size <bytes>` | Chunk size (`0` = default, or power of two within protocol limits) |
| `--split-key` | Print `Bare link:` and `Key:` separately on `stdout` |
| `--code` / `--reusable-code` | Issue a 9-digit one-time or reusable pickup code with full link access (exclusive; official reusable requires sign-in) |
| `--browser-trace` | Append `trace=1` to links for browser diagnostics |

## Download

```sh
wind get [options] <link>
wind get [options] --code [<digits>] [--front-url <url>]
```

Downloads into `-o` (default `.`, created if missing) and auto-resumes compatible unfinished downloads. Bare links require `--key` or prompt on `stdin`.

| Option | Effect |
|---|---|
| `-o <directory>` | Output directory (default `.`) |
| `--only <path>` | Relative catalog path starting with root name, e.g. `photos/a.jpg` (repeatable; folders include descendants) |
| `--key <key-string>` | Separate read key for a bare link |
| `--code [<digits>]` | Join via 9-digit pickup code (omit digits for hidden input/`stdin`); optional `--front-url <url>` |
| `--redownload` | Start a separate download in a new reserved destination, keeping existing progress |
| `--connectivity <policy>` | `auto` (default: relays + direct WebRTC + TURN), `relay-only` (no ICE), or `p2p-only` (relay signaling only) |
| `--wait-timeout <duration>` | Max wait for initial join and each reconnect (`10`/`10s`; `0` = 10s initial, unlimited reconnect) |

**Output layout**: 1 file -> `<file>`; 1 folder -> `<dir>/...`; partial folder (`--only`) -> `<dir>-selection/...`; multiple roots -> `windshare/...`.

## Resume

```sh
wind resume list -o <directory>
wind resume retry [-o <directory>] [--operation <id> [--restart-file <checkpoint-id>]] [--only <path>]... [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>] <link>
wind resume discard -o <directory> --item <N>
```

- `list`: inspect unfinished, resumable, blocked, or cleanup-pending operations (`operation_id`, `restart_id`).
- `retry`: resume a matching saved operation in an existing `-o` directory (never starts a new download). `--operation` picks a task; `--restart-file` resets one incompatible checkpoint.
- `discard`: requires interactive confirmation (`discard N`) to delete verified `.windshare-tmp/<op>/` scratch files; published and unrelated files stay.
- See [native output](native-output.md) for checkpointing and recovery details.

## Sharing defaults

CLI and desktop share `windshare/config.json` in the user config dir (`WINDSHARE_CONFIG_FILE` overrides). HTTP/WS requests honor `HTTPS_PROXY`, `HTTP_PROXY`, `ALL_PROXY`, and `NO_PROXY`.

```sh
wind relay add <url> [--access-key <key> | --anonymous] [--name <device>] [--no-browser] [--trust-console <origin>]
wind relay onboard <url> [--name <device>] [--no-browser] [--trust-console <origin>]
wind relay list | mode <automatic|selected> | enable|disable|remove <url>
wind relay community <on|off> | frontend <url|default>
wind relay cancel <url> | cleanup <url>
wind config import <file|-> [--front-url <url>] [-v|--verbose]
```

- `relay add` / `onboard`: pair via browser console (`--no-browser` prints the URL; `--trust-console <origin>` skips prompt). `relay add` also accepts `--access-key` (service key) or `--anonymous` (guest). `cancel` aborts pending setup; `cleanup` retries revocations.
- `relay mode`: `automatic` combines enabled saved relays with official and optional community nodes; `selected` uses only enabled saved relays.
- `config import`: validate and replace saved defaults from a JSON file or `stdin` (`-`).

Example `config.json` (optional `turn_services`, up to 8):

```json
{
  "front_url": "https://share.example",
  "profiles": [{ "url": "https://share.example", "access_key": "device-key", "credential_role": "service" }],
  "active_relays": ["https://share.example"],
  "configured_relays_only": true,
  "turn_services": [
    { "id": "office", "kind": "coturn", "urls": ["turn:office.example:3478"], "shared_secret": "secret" },
    { "id": "cf", "kind": "cloudflare", "role": "fallback", "key_id": "key-id", "api_token": "api-token" }
  ]
}
```

TURN `kind`: `coturn` (`urls`, `shared_secret`; default `parallel`), `cloudflare` (`key_id`, `api_token`; default `fallback`), `shared_static` (`urls`, `username`, `password`; default `parallel`).

## Account

Manages the official-network account shared with Desktop (for official relays and official `--reusable-code` pickups). `wind account` alone shows status.

```sh
wind account [status [--json]] | register | resume | refresh
wind account login <username> | password <username> [--password-stdin]
wind account email <address> | verify <code> | revoke <credential>
```

## Network & Diagnostics

```sh
wind doctor network [--probe] [--redact] [--json]
wind setup network [--skip|--remove] [--non-interactive] [--json]
```

- `doctor network` checks interfaces and firewall state (`--probe` tests sockets, STUN, and relay WebSockets); `setup network` manages Windows firewall rules. See [installation](installation.md#network-diagnostics).
- `share`, `get`, and `resume retry` accept `-v`/`--verbose` (also `config import`), `--trace <file>`, or `--trace-dir <dir>` (mutually exclusive; `-` unsupported) for redacted NDJSON traces. See [diagnostics](diagnostics.md).

Source: [`cmd/wind/`](../cmd/wind/), [`engine/`](../engine/).
