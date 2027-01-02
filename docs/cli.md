# CLI

> WindShare is in rapid development, and the CLI may change along with the implementation.
> This page only outlines the CLI's shape and vocabulary. The code under [`cmd/wind/`](../cmd/wind/)
> and [`engine/`](../engine/) is the source of truth for specifics.

`wind` shares local files and directories, downloads by link or pickup code, enrolls or imports relay settings,
and inspects or discards unfinished downloads. Capability links, split keys, pickup codes, and version output
(`wind --version`, `-V`, `version`) are written to stdout; progress, prompts, and diagnostics go to stderr.
See [installation](installation.md).

## Maintenance

- Keep only what is needed to understand the CLI's shape and vocabulary; added detail is a regression, not an improvement.
- State current facts only: no recommendations, constraint rules, or plans.
- Leave constants, limits, exit codes, timing, and platform edge cases to the code; link to it instead of copying.
- When the shape or vocabulary changes, replace or delete the affected lines, and keep the page about its current size.

## Share

```text
wind share <path...> [--relay <url>]... [--configured-relays-only] [--front-url <url>] [--idle-timeout <duration>] [--block-size <bytes>] [--split-key] [--code | --reusable-code] [--browser-trace]
wind s <path...> [options]
```

- `wind s` is an alias for `wind share`. Repeated paths count once. Each distinct selection gets its own top-level entry, even inside another selected folder. Top-level names must be unique ignoring case.
- For each directory, the sender lists up to 16 examples in case-insensitive name order, covering each cause. A group of conflicting names takes one example and counts every skipped item.
- Shared paths include the selected root name. WindShare skips items beyond 256 components or 32 KiB of NFC-normalized UTF-8, or whose original path is too long for the sender. Share the item or its parent directly to shorten the path.
- Commits the selected roots, registers the descriptor with active relays, prints the capability link once a relay admits sessions, and serves reads on demand. `--idle-timeout` limits consecutive inactivity. Public relays cap the duration. Configured-only shares default to unlimited.
- Default stdout output is `Link: <link>`. `--split-key` prints `Bare link: <link-without-key>` and `Key: <key>`.
- On a pickup-enabled frontend, `--code` adds a one-time code for one session. `--reusable-code` allows repeated pickups while sharing. Official frontends require sign-in only for repeated pickups, even with a private relay. Each pickup grants full link access, even with `--split-key`. If code issuance fails, the link stays available.
- Automatic sharing combines saved active relays, official nodes and eligible community nodes. `--configured-relays-only` uses saved active relays. Repeat `--relay` to choose the complete set for one share.
- `--front-url` overrides the saved frontend; otherwise the release's built-in frontend applies. `--browser-trace` enables browser receiver diagnostics.

### Sharing defaults

```text
wind relay add <url> [--access-key <key> | --anonymous] [--name <device>] [--no-browser] [--trust-console <origin>]
wind relay onboard <url> [--name <device>] [--no-browser] [--trust-console <origin>]
wind relay list | mode <automatic|selected> | enable <url> | disable <url> | remove <url>
wind relay community <on|off> | frontend <url|default>
wind relay cancel <url> | cleanup <url>
wind config import <file|-> [--front-url <url>] [-v|--verbose]
```

- Confirm a separate console before sending your device name. CLI and desktop remember the origin locally for each paired relay. Copying `config.json` alone does not transfer consent.
- Native HTTP and WebSocket requests use `HTTPS_PROXY` for HTTPS/WSS or `HTTP_PROXY` for HTTP/WS, then `ALL_PROXY`. They honor `NO_PROXY` and never retry a failed proxy directly. Restart the command or app after changes. P2P and local gateway discovery are independent.
- Community DNS may return Fake-IP addresses from a tunnel or gateway when no public address is available. Relays verified over those addresses or a proxy cannot supply community STUN.
- Browser approval retries through outages and capacity limits until the code expires. After freeing a slot, approve the same code again. If you quit before receiving a key, start again.
- Installation pauses when full or after 30 seconds offline. Repeat the command to resume if the relay profile is unchanged. After editing or removing the profile, or before switching to a key or guest access in the CLI, abandon the pairing with `relay cancel <url>`.
- A separate console requires a public HTTPS origin. For proxied requests, the proxy resolves the destination and WindShare cannot verify its final IP. Direct connections to a separate console or a relay discovered on a public IP must stay public, including on retry and cancellation. Loopback addresses may use different ports with the same scheme.
- For browser pairing without a terminal prompt, pass `--trust-console https://console.example.com`. The origin including port must match even on retries or after prior approval. `--no-browser` leaves the approval link for you to open.
- `relay add` opens owner pairing for a native relay with a console. Use `--anonymous` for guest access to an open relay, or `--access-key` for a manual credential. `relay onboard` explicitly pairs this device through the owner or service account.
- `config import` reports skipped entries by their original `active_relays` indices. Check `wind relay list`. Use `relay enable` for a disabled relay or reauthorize it if marked `remove and add again`.
- Ambiguous paths can route a key to another service. Verify the target and percent-encode the path consistently in `profiles[].url` and `active_relays[]`. Importing the corrected configuration authorizes the supplied key, even if unchanged.
- New relays are enabled while a slot is free. `relay community off` keeps the official network available in automatic mode. `relay list` shows the shared CLI and desktop settings.
- Ctrl+C abandons active pairing. SIGHUP and SIGTERM preserve a claimed key for the next attempt. `relay cleanup <url>` retries revocations without cancelling a newer installation. If records are unreadable, check the relay consoles for unused credentials.
- `config import` validates and replaces the saved sharing configuration from a JSON file or stdin (`-`). This invalidates unfinished pairings. If local records still need updating, the import reports success with a warning. If the result is uncertain, check `wind relay list` before retrying.
- Settings live in `windshare/config.json` under the user configuration directory (or `WINDSHARE_CONFIG_FILE`). `bootstrap_nodes` accepts independent HTTPS gossip seeds. `config.json.state/` holds enrollment, network rollback protection and the signed peer cache.

```json
{
  "front_url": "https://your-site.example",
  "profiles": [{ "url": "https://your-site.example", "access_key": "your-device-key", "credential_role": "service" }],
  "active_relays": ["https://your-site.example"],
  "configured_relays_only": true
}
```

## Download

```text
wind get <link> [-o <directory>] [--only <path>]... [--redownload] [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>]
wind get --code [<digits>] [--front-url <url>] [download options]
```

- `--code` reads nine digits privately from the terminal or one line from stdin. Inline codes may remain in shell history. `--front-url` overrides the saved or built-in website with the sender’s base URL (omit the pickup page suffix `/p`).
- Retry a connection timeout in the same terminal without another code. Non-interactive pickups retry the first connection once unless `--wait-timeout` is positive. The CLI forgets the grant on exit.
- `--wait-timeout` limits the wait for the first connection and each later reconnection. `0` uses the default first-join limit and waits indefinitely after joining. A bare integer is seconds (`10` or `10s`).
- Joins the share, resolves the selected catalog paths (`--only`, repeatable), and writes the result under `-o` (default `.`), validating `-o` before connecting and creating a missing `-o` directory when starting the download. Paths are relative, slash-separated, case-sensitive, and start with the shared file or folder name (`d/a.txt` when sharing `d`); a trailing directory slash and equivalent Unicode forms are normalized, and repeated paths are ignored. A bare link uses `--key` or prompts for the key on stdin.
- Terminal result states are `success`, `partial`, `paused`, `stopped`, and `failed`. Source omissions produce `partial` with a nonzero exit status; published files remain complete. The sender reports sampled skipped names and reasons, including missing permissions and sibling names that match ignoring letter case or Unicode form. A skipped directory excludes its whole subtree. Fix source access or names and share again; retrying the same link does not restore omitted items.

| Selection | Saved as |
|---|---|
| One file | `<filename>` |
| One directory | `<directory>/...` |
| Part of one directory | `<directory>-selection/...` |
| Multiple roots | `windshare/...` |

| `--connectivity` | Behavior |
|---|---|
| `auto` | Schedules content across application relays, direct WebRTC, and on-demand TURN lanes. |
| `relay-only` | Transfers content only through application relays; creates no ICE connections. |
| `p2p-only` | Uses relays for signaling and transfers content only over direct WebRTC paths. |

### TURN services

CLI and desktop senders use the same `config.json`. Configure up to eight services. Each receiver can use up to four alongside its direct and application-relay lanes.

```json
{
  "profiles": [],
  "turn_services": [
    {
      "id": "office",
      "kind": "coturn",
      "urls": ["turn:office.example:3478"],
      "shared_secret": "your-coturn-secret"
    },
    {
      "id": "backup",
      "kind": "cloudflare",
      "role": "fallback",
      "key_id": "0123456789abcdef0123456789abcdef",
      "api_token": "your-turn-key-token"
    }
  ]
}
```

`coturn` and `shared_static` default to `parallel` for sustained network demand. Manual Cloudflare keys and enrolled managed relays default to `fallback` for stalled or slow delivery. A `shared_static` service takes `urls`, `username`, and `password`. Use a dedicated account. Receivers can reuse it after a share ends until the provider rotates or revokes its password.

## Resume

```text
wind resume retry [-o <directory>] [--operation <id>] [--only <path>]... [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>] <link>
wind resume list -o <directory>
wind resume discard -o <directory> --item <N>
```

- `get` automatically reopens matching progress. `resume retry` searches an existing `-o` directory (default `.`) for the same link and selection, optionally choosing `--operation`, and refuses to create a directory or start a new download when none matches.
- Recoverable interactive failures offer retry, discard, or exit. Retry keeps the operation and verified ranges. Relays still in cooldown wait out their original deadlines while other routes can reconnect immediately. Missing `--only` paths are listed as typed (up to 20), exiting with status 2; when every matched file is published, its empty `.windshare-tmp/<op>/` scratch directory is removed while keeping completed files, and unfinished matched files keep their saved operation. Ctrl+C exits; unattended runs report retained progress and printed `resume` commands naming `-o` without prompting.
- `get --redownload` starts a separate task in a collision-safe destination. While the share is available, automatic continuation still targets the original task. `resume retry --operation <id>` selects either task.
- Delivered files stay completed within a task even after being moved or deleted. If the sender cannot verify a file's revision, its saved ranges stay on disk. Retry with the same link once the source is available. Only matching revisions can reuse those ranges. Checkpoints survive normal exit; a crash may lose the latest unsaved ranges. See [native output](native-output.md).
- Items whose source changed after the link was created are listed as `changed at the source` and need a new link; when nothing else is unfinished, the download stops and automatically removes verified temporary files while keeping completed files.
- After a confirmed stop, `get` and `resume retry` clear eligible unfinished downloads of that share in the chosen directory, including independent downloads and other selections, even with `--operation`. An authenticated sender stop covers all of them. Relay stops must cover each task's original candidates in one round. Completed files and busy or unverifiable tasks stay on disk.
- `resume list -o <directory>` shows the `operation_id` for `resume retry --operation` and the temporary file, destination, or directory to inspect. Check the destination first. It may already be complete. Move a conflicting file aside or restore the original temporary file, then retry to reuse saved progress.
- `resume discard` confirms the selected operation before removing its verified scratch files. Published files and unrecognized entries remain in place. If cleanup stays pending, close apps using the files. For `stage-ownership-unknown`, inspect the listed `review_directory` and move unverified `.part` files out before retrying.
- Discarding unfinished output that delivered no files (automatically when a new link is needed, by the interactive discard choice, or by `resume discard`) also removes its verified result folder if it holds nothing but empty directories, so the next download of that folder keeps its name. Cleanup is best effort and never deletes files or links; finished downloads (including missing-`--only` selections and pending scratch cleanup retries) keep delivered empty directories.

Ctrl-C, SIGTERM, and SIGHUP request graceful shutdown and return the command's normal exit status. Repeated SIGTERM/SIGHUP keep cleanup running; a second Ctrl-C forces exit 130. `nohup` keeps ignoring SIGHUP.

Canceling `share` before publication exits 0 after successful cleanup and reports that no link was published. The `sharing_stopped` trace event records `publication` as `unpublished` or `published`; exit 0 alone does not prove publication.

## Diagnostics

`share`, `get` and `resume retry` support these diagnostics.

- `-v` or `--verbose` writes milestones to stderr. `config import` also accepts this option.
- `--trace <file>` writes one run's NDJSON trace to a new file.
- `--trace-dir <directory>` generates a trace file in that directory.

Traces record lifecycle, connectivity, catalog, content, and provider diagnostics while redacting links, keys, credentials, relay routing queries, and file content.

## Code

| Topic | Packages |
|---|---|
| Command dispatch, flags, exit codes | [`cmd/wind`](../cmd/wind/), [`cmd/wind/internal/cli`](../cmd/wind/internal/cli/), [`internal/buildinfo`](../internal/buildinfo/) |
| Configuration import and storage | [`cmd/wind/internal/configcommand`](../cmd/wind/internal/configcommand/), [`engine/relayconfig`](../engine/relayconfig/) |
| Relay enrollment | [`engine/relaysetup`](../engine/relaysetup/) |
| Resume inventory and discard | [`cmd/wind/internal/resumecommand`](../cmd/wind/internal/resumecommand/), [`engine/recovery`](../engine/recovery/), [`adapters/filesystem`](../adapters/filesystem/) |
| Terminal events and rendering | [`cmd/wind/internal/humanoutput`](../cmd/wind/internal/humanoutput/), [`cmd/wind/internal/terminalcanvas`](../cmd/wind/internal/terminalcanvas/) |
| NDJSON run trace | [`internal/diaglog`](../internal/diaglog/), [`core/diagnostics`](../core/diagnostics/), [`core/testvectors`](../core/testvectors/) |
| Share and receive runtime | [`engine`](../engine/), [`osfs`](../osfs/) |
