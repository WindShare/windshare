# Official network operations

Link host: `ws.ourworld.top` (backup: `windshare.cc`), serving one web build across an independent Cloudflare Worker and mainland servers. Keep account IDs, host inventories, and deployment status in local `*_gitignore` files, and private keys/API credentials outside the checkout.

**Trust boundary**: Only hosts whose admins are all trusted may serve the frontend, API ingress, or installers. Node-only hosts must never receive frontend/API TLS keys, DNS credentials, signing keys, or authority credentials; their TLS certificate covers only their own node hostname.

## Provisioning

- **Split DNS & Cloudflare SaaS**: Keep `ourworld.top` on split-line DNS—mainland `ws.ourworld.top` points to approved frontend hosts; overseas CNAMEs to the `windshare.cc` SaaS fallback (proxied AAAA `100::`, no origin). Validate the custom hostname and cert before publishing, keep the exact `ws.ourworld.top/*` Worker route ([Worker origin setup](https://developers.cloudflare.com/cloudflare-for-platforms/cloudflare-for-saas/start/advanced-settings/worker-as-origin/)), disable automatic RUM so regions serve identical HTML, and provision only required hostnames (budget alerts do not cap usage).
- **TLS ingress**:
  - **Caddy**: Import `/etc/caddy/sites/windshare.caddy` from [Caddyfile.template](Caddyfile.template) (set `WINDSHARE_NODE_HOST`); on trusted mainland API ingress hosts also import [authority.Caddyfile.template](authority.Caddyfile.template).
  - **Nginx**: Render [nginx.conf.template](nginx.conf.template) (`envsubst '${NODE_HOST} ${FRONTEND_TLS_DIR} ${NODE_TLS_DIR}'`) plus [nginx-authority.conf.template](nginx-authority.conf.template) (`${API_TLS_DIR}`) for API ingress, or [nginx-node.conf.template](nginx-node.conf.template) (`${NODE_HOST}`) for node-only hosts; each TLS dir holds `fullchain.pem` and `privkey.pem`. Merge [nginx-workers.conf.template](nginx-workers.conf.template) outside `http`, verify the service FD hard limit, run `nginx -t`, and reload.
- **Node host (`wsrelay`)**: Create system user `windshare-network`; install releases under `/opt/windshare-network/releases/` with `current` symlink (use [host upgrades](#official-node-upgrades) thereafter). Install [windshare-network.service](windshare-network.service) and `/etc/windshare-network/node.json` (root-owned `0644`, binary executable): replace `REPLACE_NODE_HOST`, set `node.ceiling.bytes_per_second`, and preserve the identity file across upgrades. Complete [authority enrollment](../../relay-rust/crates/network-authority/README.md) before enabling mainland relay service.
- **Metered overseas nodes**: Set the purchased byte allowance and UTC reset day (1–28) from [node.metered.example.json](node.metered.example.json) before enabling relay. Settings hot-reload every second, but the SQLite budget ledger persists across restarts and the billing day cannot change once established. Reservations use 1 MiB batches (may over-count unused batches after a crash), and host billing also counts non-relay traffic.
- **Firewall & readiness**: Open TCP 443 and (STUN nodes only) UDP 3478; keep TCP 8484 on loopback (ingress overwrites `X-Windshare-Source-Ip`; `wsrelay` trusts loopback only). Start `windshare-network.service` and check `/.well-known/windshare` plus `node_settings_changed`, `relay_pacing_disabled`, `relay_service_unavailable`, and `node_load_summary` logs.
- **Pickup Worker** ([pairing-worker](../../relay-rust/crates/pairing-worker)): Run `npm ci && npm test`, deploy with `npx wrangler deploy`, and set `TRUSTED_PROXY_IPS` to the authority's comma-separated ingress IPv4/IPv6 list before mainland traffic. Route `api.ourworld.top/v1/pairing/*` and mainland upstream `pairing.windshare.cc` ([Caddy](authority.Caddyfile.template) / [Nginx](nginx-authority.conf.template)) to this Worker. No signing secrets are needed—reusable codes verify offline against `AUTHORITY_ROOT` in `wrangler.toml` (matching `authority.root` in [release.json](release.json)); anonymous senders remain one-time only. Verify one-time and reusable pickups on both ingress paths.
- **Donations Worker** ([services/donations](../../services/donations)): Provision `donate.ourworld.top` on the same SaaS fallback, issue its DNS-01 cert on `cn1`, import [ingress.Caddyfile](../../services/donations/ingress.Caddyfile), and set `TRUSTED_PROXY_IPS` via `pnpm exec wrangler secret put TRUSTED_PROXY_IPS` with `cn1`'s IPv4 and IPv6 egress addresses (omitting IPv6 collapses mainland traffic into one `/64` rate-limit bucket). Point AliDNS mainland A to `cn1` and overseas CNAME to the SaaS fallback; verify `/healthz` and `/admin#codes` on both lines.

## Certificate renewal

- **Split-line hosts (`ws.ourworld.top`, `api.ourworld.top`, `donate.ourworld.top`)**: Install pinned `acme.sh` 3.1.6 in `/opt/windshare-acme/3.1.6` with state in `/var/lib/windshare-acme` (`0700`). Grant a dedicated RAM identity [alidns-renewal-policy.example.json](alidns-renewal-policy.example.json) (zone-scoped, filled with account ID, zone, and renewal host's source IP without `/32`; save locally as `alidns-renewal-policy_gitignore.json`) and store `Ali_Key`/`Ali_Secret` in `/etc/windshare-network/credentials/alidns.env` (root `0600`). Issue each host separately with `--server letsencrypt --dns dns_ali --keylength ec-256 -d <host>` into `/etc/windshare-network/tls/<host>/{fullchain,privkey}.pem` (dirs `0750`, files `0640`, `root:<caddy|nginx-group>` so all targets stay under `ReadWritePaths` in [windshare-cert-renewal.service](windshare-cert-renewal.service)). Set `--reloadcmd` to `caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile && systemctl reload caddy` (or `/usr/local/libexec/windshare-reload-nginx`), enable [windshare-cert-renewal.timer](windshare-cert-renewal.timer), and exercise issuance, cleanup, and reload before enabling split DNS.
- **Node-only Nginx hosts**: Install pinned `lego` 5.5.2 at `/opt/windshare-acme/lego-5.5.2` with `/var/lib/windshare-node-acme` (`root`, `0700`) and Nginx-readable `/var/lib/windshare-node-acme-webroot`. Bootstrap the HTTP block from [nginx-node.conf.template](nginx-node.conf.template) before first HTTP-01 issuance, then enable HTTPS. Set `NODE_HOST` and `ACME_ACCOUNT` in `/etc/windshare-network/node-acme.env`; install [reload-nginx.sh](../../scripts/deploy/network/reload-nginx.sh) as `/usr/local/libexec/windshare-reload-nginx` and enable `windshare-node-cert-renewal.{service,timer}`.
- **Host withdrawal**: Remove DNS and certificate access first, generate a new frontend private key, and revoke every certificate using the exposed key—deleting copies on another admin's host is insufficient.

## Release

- **Mainland directory sync**: Install Linux `./cmd/network-sign` at `/opt/windshare-network/network-sign`, create `/srv/windshare/directory` (`0755`, `windshare-network`), and enable `windshare-directory.{service,timer}`. It polls the authority every minute under a shared lock with the web installer (60s ingress TTL with release-bundle fallback; expired revisions move to `.expired` and return uncached 503). Update `network-sign` before updating the frontend; export the signed release head per [README.md](README.md).
- **Frontend & download installers** (approved frontend hosts only; requires Python 3.12+, web-server read on `/srv/windshare`, and sudo access for the deploy SSH user): install [install-web.sh](../../scripts/deploy/network/install-web.sh) as `/usr/local/sbin/windshare-install-web` and [install-downloads.sh](../../scripts/deploy/network/install-downloads.sh) as `/usr/local/sbin/windshare-install-downloads` (root `0755`; both atomically switch releases, verify digests, and retain 3 versions). Keep ingress serving `/get-wind.sh` from `/srv/windshare/current/web` and `/downloads/*` solely from `/srv/windshare/downloads`.
- **GitHub Actions config**:
  - Repo variables: `OFFICIAL_FRONTEND_NODES` (JSON array of trusted aliases, default `["cn-a"]`; seed `/srv/windshare/downloads/` once with `windshare-install-downloads` before adding a host so CI's ingress probe passes) and `OFFICIAL_NETWORK_ENABLED=true`.
  - Environment `official-<alias>`: `SSH_HOST`, `SSH_USER`, `SSH_PRIVATE_KEY`, pinned `SSH_KNOWN_HOSTS`.
  - Environment `official-cloudflare`: `CLOUDFLARE_API_TOKEN` (Workers/Routes, Zone Read, SSL & Certificates Read), `CLOUDFLARE_ACCOUNT_ID`, `CLOUDFLARE_WORKER_NAME`, `CLOUDFLARE_ZONE_ID` (`windshare.cc`), `DIRECTORY_KV_ID`.
  - Root releases publish one web build to Cloudflare (metadata -> GitHub Releases) and mainland hosts; mainland binary mirrors sync independently. Use **Publish official network frontend** to retry a released SHA/version (regional uploads are not globally atomic; rerun failed targets).
- **`windshare-cli-*` rename rollout**: Before the first `windshare-cli-*` release, update both host installers on every node (CI checks both SHA-256 digests). Deploy the frontend first, then switch mirrors; to roll back to a pre-rename frontend, run `sudo /usr/local/sbin/windshare-install-downloads activate <old-version>` on each node first.
- **Mirror verification**: After every independent mirror `install` or `activate`, run with Bash, `curl`, and Node 24 (bypasses split DNS):

```sh
bash scripts/deploy/network/verify-mainland.sh downloads "$NODE_HOST" "$VERSION"
```

If CLI archives are missing, update the installer, repeat `install` with all client files and the original `SHA256SUMS`, and rerun.

## Test a new node

- Enroll as **Canary** in the authority console and wait for a heartbeat confirming the current policy version. Using a separate `WINDSHARE_CONFIG_FILE`, pair a restricted relay once (`wind relay onboard <url>`), run `wind share <small-file> --relay <url>`, and verify `wind get <link> --connectivity relay-only` from another device. Verify STUN-only nodes with an external UDP Binding request, then **Activate**.
- Monitor TLS expiry and public UDP STUN reachability externally; on mainland frontends, alert on `windshare-directory.service` failures and mirror revision drift against the authority's public directory.

## Official node upgrades

- **Order & compatibility**: Upgrade the authority first ([authority fleet ops](../../relay-rust/crates/network-authority/README.md#fleet-operations)); do not roll authority back after storing `standard_limit`, and keep matching builds for signed status v4 and block snapshots. Migrate any `connections.business`/`business_per_source` to [role limits](../../relay-rust/crates/relay-native/README.md#configuration), ensure Nginx [worker limits](nginx-workers.conf.template) are merged (2 connections per proxied WebSocket + headroom), and verify active pools in `node_settings_changed`.
- **Schema rebuild (pre-v9 -> v9)**: **Drain**, check remaining published shares/pending usage and record contribution limits, stop the service, back up the SQLite DB with its WAL, start fresh keeping the identity file and `.console.sqlite`, then reapply contribution limits and verify budgets before reopening (cross-schema rollback requires the matching DB backup).
- **Binary upgrade**: Keep node state in `/var/lib/windshare-network`. For planned restarts, **Drain** until `applied_policy_version == node.policy_version` and `active_sessions == 0` (existing shares keep accepting joins; urgent repairs can restart directly). Update the host helper and stream the binary (verifies SHA-256, runs `wsrelay --check-upgrade /etc/windshare-network/node.json` as `windshare-network`, switches `current`, advances `last-healthy` only after systemd + loopback `/healthz` pass with auto-rollback on failure, and retains 3 releases):

  ```sh
  sudo install -o root -g root -m 0755 scripts/deploy/network/install-wsrelay.sh \
    /usr/local/sbin/windshare-install-wsrelay
  ssh "$SSH_ALIAS" sudo -n /usr/local/sbin/windshare-install-wsrelay \
    "$GIT_COMMIT" "$SHA256" < ./wsrelay-linux-amd64
  ```
- **Post-upgrade**: Verify `curl -fsS https://<node>/.well-known/windshare` externally, check `journalctl -u windshare-network` for startup/STUN warnings, confirm a fresh heartbeat in the authority console, then **Activate** (re-run the relay/STUN check in [Test a new node](#test-a-new-node) on protocol, transport, or STUN changes).

## Relay capacity

Analyze `node_load_summary` logs offline (Python 3.10+; stdin or JSONL path) with [analyze-relay-load.py](../../scripts/deploy/network/analyze-relay-load.py):

```sh
journalctl -u windshare-network --since '24 hours ago' --all -o json --grep 'node_started|node_load_summary' |
  python3 scripts/deploy/network/analyze-relay-load.py
```

- **Usage**: Use `--high-watermark <pct>` (default `85`), `--json` for coverage and per-tier idle counts, and `--since <upgrade-time>` after upgrades to verify effective limits in `latest_capacity`. Keep `node_started` in logs so restarts, counter drops, and >90s gaps break intervals cleanly (a trailing `node_started` clears `latest_capacity` until the next summary).
- **Refusals & pressure**: Never add `admission_refusals_total` to per-gate `refusals` totals (overlaps deciding gates). Only sustained `sender`, `public_sender`, or `resident` pressure justifies considering idle eviction—HTTP, control, attempt-rate, or single-source spikes alone do not. Under high resident usage, compare `share_actor` (pre-role selection; includes transient actors) and `resident_global` (registration) separately; `share_actor` refusals alone do not prove resident exhaustion. `public_sender_threshold` is emitted only under a finite public ceiling and drops below `public_sender_limit` as receivers exceed their reserve.
- **Idle candidates**: Sums `idle_anonymous_ge_6m` and `idle_standard_ge_10m` (published routes with no confirmed receiver; routes can recur across samples). Direct transfers and other relays are invisible here, so prior idle counts cannot predict avoided refusals or eviction errors. Analysis never triggers eviction.

## Network measurements

- **Peak coverage**: During each region's evening peak, collect CLI diagnostics and `iperf3 --json` TCP/UDP results across CN-A, CN-B, an overseas vantage point, and home networks in both zones (recording ISP, endpoints, loss, throughput, registration, and first-join success). Keep `global_pair_covers_mainland=false` until the admitted pair has measured coverage.
- **Mobile handoff**: On real iOS, iPadOS, and Android devices, record WeChat/QQ versions and verify `#fragment` preservation through "Open in Browser" and copy-link fallback, plus preview, file saving, streamed ZIP, WebRTC, and same-origin resume in the system browser.
