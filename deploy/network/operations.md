# Official network operations

The link host is **ws.ourworld.top**; **windshare.cc** is the backup entry.
Use an independent frontend Worker and the same web build on mainland servers.
Only hosts whose administrators are all trusted may serve the frontend, API ingress, or installers.
Node-only hosts must not receive frontend or API TLS keys, DNS credentials, signing keys, or
authority credentials; their own TLS certificate covers only their node hostname.
Keep account IDs, host inventories, and deployment status in local `*_gitignore`
records. Private keys and API credentials stay outside the checkout.

## Provisioning

1. Keep `ourworld.top` on split-line DNS. Mainland answers for `ws.ourworld.top`
   point only to approved frontend hosts; overseas answers CNAME to the SaaS fallback in `windshare.cc`.
   The fallback is a proxied AAAA `100::` record, without an origin server.
   Validate the `ws.ourworld.top` custom hostname and its certificate in Cloudflare
   for SaaS before enabling publication. The deployment retains an exact
   `ws.ourworld.top/*` Worker route. Follow Cloudflare's
   [Worker origin setup](https://developers.cloudflare.com/cloudflare-for-platforms/cloudflare-for-saas/start/advanced-settings/worker-as-origin/).
   Disable automatic RUM injection for this zone so both regions serve identical HTML.
   Provision only the required custom hostnames; budget alerts do not cap usage.
2. Reuse the host's TLS ingress. Import `/etc/caddy/sites/windshare.caddy` on each
   mainland host; `Caddyfile.template` shows the configuration with a DNS-01 certificate.
   Set `WINDSHARE_NODE_HOST` when rendering its node hostname. On trusted mainland API
   ingress hosts, also import `authority.Caddyfile.template` after DNS-01 issuance.
   Alternatively render `nginx.conf.template` with
   `envsubst '${NODE_HOST} ${FRONTEND_TLS_DIR} ${NODE_TLS_DIR}'` and, for API ingress,
   `nginx-authority.conf.template` with `envsubst '${API_TLS_DIR}'`.
   Each TLS directory contains `fullchain.pem` and `privkey.pem`. Hosts without the
   frontend or API ingress role use `nginx-node.conf.template`, rendering only `${NODE_HOST}`.
   Merge [worker limits](nginx-workers.conf.template) into the main Nginx config, outside `http`.
   Check the service file descriptor hard limit, run `nginx -t`, then reload.
3. Create a `windshare-network` system user, install each `wsrelay` under
   `/opt/windshare-network/releases/`, and point `current` to the selected release.
   Install `windshare-network.service` and the complete node configuration at
   `/etc/windshare-network/node.json`. Replace `REPLACE_NODE_HOST` and set
   `node.ceiling.bytes_per_second` to the public egress allowance before enabling relay.
   Preserve the generated identity file across upgrades.
   Keep unit/config files root-owned with mode 0644 and the binary executable.
   Follow [authority enrollment](../../relay-rust/crates/network-authority/README.md)
   before enabling mainland relay service and publishing its relay role.
4. For a metered overseas node, set the purchased byte allowance and UTC reset day
   (1–28) in `node.metered.example.json` before enabling relay service. The example
   is not a purchased quota. Configuration reloads every second; budget storage
   stays in the relay database across restart. A billing day cannot change after
   that database has established a ledger. Reservations use 1 MiB batches and may
   conservatively count unused batches and pending socket writes after a crash.
   Host billing also counts non-relay traffic.
5. Open TCP 443 and, only for STUN nodes, UDP 3478. Keep TCP 8484 on loopback.
   Ingress overwrites `X-Windshare-Source-Ip`; the service trusts only loopback.
   Start `windshare-network.service`; inspect `/.well-known/windshare` and the
   `node_settings_changed`, `relay_pacing_disabled`, `relay_service_unavailable`, and `node_load_summary` logs.

For subsequent binary changes use the [host installer](#official-node-upgrades).

### Relay capacity

Run the [offline analyzer](../../scripts/deploy/network/analyze-relay-load.py) with Python 3.10+
on the node, or pass a chronological wsrelay JSONL file as its argument.

```sh
journalctl -u windshare-network --since '24 hours ago' --all -o json --grep 'node_started|node_load_summary' |
  python3 scripts/deploy/network/analyze-relay-load.py
```

The report groups minute samples by `node_id`. Use `--high-watermark 80` to change
the default 85% threshold and `--json` for coverage and per-tier idle counts.
For upgrade checks, set `--since` to the upgrade time. Check `latest_capacity.observed_at`
and compare the effective pool, source and public limits with the expected settings.
The snapshot uses only the last summary. Missing fields appear as `-` (JSON
`null`). A trailing `node_started` clears the snapshot until the next summary.

P95 uses nearest rank. High time spans adjacent high samples under the same
configured limit. One isolated peak adds no time. A zero public threshold is
reported separately. Keep `node_started` in raw logs. Restarts, counter decreases
and gaps over 90 seconds break runs and exclude that interval from deltas.

`refusals_at_high` names the observed `pool` for each refusal gate. An interval
counts once per gate when the same tier or pool is high at both ends under
unchanged settings. The rejected tier is unknown.
Counter coverage uses all high intervals. Idle coverage uses intervals with at
least one refusal. Of those with both idle counts at the start, `with_candidates_pct`
gives the percentage with at least one candidate. Each interval has equal weight.

The separate `refusals` totals count denied attempts including retries across all
usable intervals, even across limit changes. Successful handovers are excluded.
Never add `admission_refusals_total` to these counts.

- `resident_shares` counts each share once, including reservations, Grace and recovery.
  Compare this total to `resident_limit`, `resident_standard_limit` or
  `resident_anonymous_limit` for the incoming tier. Existing shares can exceed a reduced limit.
  `resident_public` sums account, anonymous and non-owner credential shares.
  During high resident usage, compare `share_actor` (before role selection) and
  `resident_global` (at registration) separately. Both use the same tier limits.
  Transient actors also take slots, so actor refusals alone cannot establish
  resident exhaustion or count failed new shares. Principal and anonymous source
  quotas (IPv4 address or IPv6 /64) are reported only in the totals.
- Sender, receiver and control pools each report a global and a per-IP tier limit.
  For example, compare `control_anonymous_limit` with `control_source_anonymous_limit`.
  Each pool total sums `*_global_refusals_total` and `*_source_refusals_total`.
  `http_request_refusals_total` measures HTTP concurrency rejections before upgrade.
  `attempt_rate_refusals_total` tracks bursts. Missing pool fields mean no listener observation.
- Public metrics are emitted only with a finite public ceiling.
  `public_sender_refusals_total` and `public_receiver_refusals_total` count
  refusals before the role pool checks.
  `public_sender_threshold` falls below `public_sender_limit` as receivers exceed
  their reserve. Check for sustained sender or resident pressure before considering
  idle eviction. HTTP, control, rate or single-source spikes alone cannot justify it.

Activation means going from zero to one confirmed receiver. First and repeat
waits use overlapping cutoffs and matched counter intervals. Grace hides a route
but preserves its history on resume. Fresh registration starts over.

Idle candidates sum `idle_anonymous_ge_6m` and `idle_standard_ge_10m` (accounts and
non-owner credentials) per sample. Only published routes with no confirmed
receiver and a known current tier qualify. A route can recur across samples.
Direct transfers and other relays are invisible here. Prior counts cannot predict
avoided refusals or eviction errors. Analysis never triggers eviction.

### Pickup Worker

From [pairing-worker](../../relay-rust/crates/pairing-worker), run `npm ci` and
`npm test`. Deploy independently with `npx wrangler deploy`. Set
`TRUSTED_PROXY_IPS` using `npx wrangler secret put TRUSTED_PROXY_IPS` with the
same comma-separated ingress IPv4 and IPv6 addresses as the authority before
enabling mainland traffic. The more specific `api.ourworld.top/v1/pairing/*`
route and the mainland [Caddy](authority.Caddyfile.template) or
[Nginx](nginx-authority.conf.template) upstream `pairing.windshare.cc` must
reach the same Worker. Verify one-time and signed-in reusable pickups across
the two ingress paths. The Worker needs no signing secrets: reusable codes
verify authority pickup tickets offline against `AUTHORITY_ROOT` in
`wrangler.toml` (matching `authority.root` in [release.json](release.json)),
while anonymous senders remain limited to one-time codes.

### Donations Worker

For the independent donations Worker, provision `donate.ourworld.top` as a SaaS custom
hostname with the same fallback. Issue and register its DNS-01 certificate on `cn1` as below,
then import [the donations ingress](../../services/donations/ingress.Caddyfile). From
`services/donations`, set the exact ingress egress addresses with
`pnpm exec wrangler secret put TRUSTED_PROXY_IPS` (include both IPv4 and IPv6 for dual-stack
`cn1`, or IPv6 upstream requests will collapse all mainland users into a single proxy `/64`
rate-limit bucket).
After certificate validation and Worker deployment, set the AliDNS mainland A record to
`cn1` and the overseas CNAME to the SaaS fallback. Verify `/healthz` and `/admin#codes` on both lines.

## Certificate renewal

Install pinned `acme.sh` 3.1.6 in `/opt/windshare-acme/3.1.6`, with private
state in `/var/lib/windshare-acme` (0700). Give a dedicated RAM identity only the
[renewal policy](alidns-renewal-policy.example.json), filling in the account ID,
DNS zone, and renewal server's public source IP (without a `/32` suffix).
Save the filled policy as `alidns-renewal-policy_gitignore.json`. The permission
scope is the DNS zone, not an individual TXT record. Store `Ali_Key` and `Ali_Secret` in
`/etc/windshare-network/credentials/alidns.env` (root-owned, 0600).

Issue each split-line host separately with
`--server letsencrypt --dns dns_ali --keylength ec-256 -d <host>` (`ws.ourworld.top`,
`api.ourworld.top` on trusted mainland API ingress hosts, and `donate.ourworld.top` on `cn1`), using the home/config
paths above. Install each host's full chain and key into
`/etc/windshare-network/tls/<host>/{fullchain,privkey}.pem` (directories `0750`,
files `0640`, `root:caddy`, or the Nginx group when using Nginx) so every DNS-01
target stays under the single `ReadWritePaths` root in `windshare-cert-renewal.service`.
Register `caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile && systemctl reload caddy`
(or `/usr/local/libexec/windshare-reload-nginx` for Nginx) as each host's
`acme.sh --install-cert --reloadcmd`. Install and enable
`windshare-cert-renewal.timer`; it checks daily and follows the CA renewal window.
Exercise DNS issuance, challenge cleanup, ingress reload, and the scheduled service
before enabling split DNS. Each renewal server needs its source IP authorized.

For node-only Nginx hosts, install pinned lego 5.5.2 at `/opt/windshare-acme/lego-5.5.2`.
Keep `/var/lib/windshare-node-acme` root-owned, mode 0700, and its separate
`/var/lib/windshare-node-acme-webroot` readable by Nginx. Bootstrap the HTTP block
from `nginx-node.conf.template` before first issuance, then enable its HTTPS block.
Set `NODE_HOST` and a node-local `ACME_ACCOUNT` in `/etc/windshare-network/node-acme.env`;
install `reload-nginx.sh` as `/usr/local/libexec/windshare-reload-nginx` and the
`windshare-node-cert-renewal` service/timer. The service issues through HTTP-01,
reloads Nginx after issuance, and checks the CA renewal window daily.

When withdrawing a frontend host, remove its DNS record and certificate access first.
Generate a new frontend private key and revoke every certificate using the exposed key;
deleting copies on a host controlled by another administrator is insufficient.

## Release

For each trusted mainland frontend, install a Linux build of `./cmd/network-sign` at
`/opt/windshare-network/network-sign` and run
`install -d -m 0755 -o windshare-network /srv/windshare/directory`. Install
`windshare-directory.service` and `windshare-directory.timer` under `/etc/systemd/system/`,
then run `systemctl daemon-reload && systemctl enable --now windshare-directory.timer`.
The timer and web installer use the same directory lock and atomically select the newest verified signed revision. Install the matching `network-sign` before updating the frontend. The timer checks the authority once per minute.
Both ingress templates serve this file with a 60-second TTL and a release-bundle fallback. If the last accepted revision expires, the timer retires it to `.expired` and ingress returns an uncached 503 until a usable revision arrives.

Set `DIRECTORY_KV_ID` in `official-cloudflare` to the authority's directory namespace.
Export the signed release head for each client release as described in the [release guide](README.md).

Install `scripts/deploy/network/install-web.sh` only on approved frontend hosts as
`/usr/local/sbin/windshare-install-web`, and `scripts/deploy/network/install-downloads.sh`
as `/usr/local/sbin/windshare-install-downloads`. Both require Python 3.12+, web-server
read access to `/srv/windshare`, and a deployment SSH user allowed to invoke them via sudo.
`windshare-install-web` reads the verified frontend `.tar.gz` from stdin (`<revision> <sha256>`),
deploys only static frontend assets under `/srv/windshare/releases`, atomically switches `current`,
and retains three releases for rollback.
`windshare-install-downloads` verifies full release checksums against `SHA256SUMS`,
publishes `/srv/windshare/downloads/<version>/`, atomically updates `/downloads/manifest.json`
and `/downloads/latest`, retains three versions, and supports `activate <vX.Y.Z>` rollback.
Keep the host Caddy/Nginx config aligned with the ingress templates so `/get-wind.sh` is served
from `/srv/windshare/current/web` while all `/downloads/*` routes are served solely from
`/srv/windshare/downloads`.

Set repository variable `OFFICIAL_FRONTEND_NODES` to the trusted frontend aliases
(JSON array, default `["cn-a"]`; add `cn-b` only when its host meets that trust requirement).
Before adding a newly provisioned frontend host to `OFFICIAL_FRONTEND_NODES`, seed its
`/srv/windshare/downloads/` mirror once with `windshare-install-downloads` so CI's ingress
self-consistency probe observes a valid `/downloads/latest`, `/downloads/manifest.json`, and
`SHA256SUMS`.
Configure their GitHub environments `official-<alias>` with `SSH_HOST`,
`SSH_USER`, `SSH_PRIVATE_KEY`, and pinned `SSH_KNOWN_HOSTS`. Configure
`official-cloudflare` with `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_ACCOUNT_ID`,
`CLOUDFLARE_WORKER_NAME`, and `CLOUDFLARE_ZONE_ID` for `windshare.cc`. The token
needs Worker deployment/routes, Zone Read, and SSL and Certificates Read for the
zone's custom hostnames.
Set `OFFICIAL_NETWORK_ENABLED=true` after provisioning. The root release workflow
builds the static frontend once and publishes it to Cloudflare (with generated download
metadata pointing to GitHub Releases) and to mainland frontend hosts; mainland binary mirrors
sync independently via `windshare-install-downloads`. The `Publish official network frontend`
workflow can retry a released SHA/version.
Concurrent regional uploads are not globally atomic; rerun a failed destination.

Before the first `windshare-cli-*` release, update **both host installers** on every node
from the workflow revision (root-owned, mode 0755). When moving to the new layout,
CI checks both scripts' SHA-256 before installing the frontend. Deploy the frontend
first, then switch the mirrors. To roll back to a pre-rename frontend, first run
`sudo /usr/local/sbin/windshare-install-downloads activate <old-version>` on each node.

After each independent mirror `install` or `activate`, run this from the deployment
checkout with Bash, curl and Node 24. Use the node's address, bypassing split DNS.

```sh
bash scripts/deploy/network/verify-mainland.sh downloads "$NODE_HOST" "$VERSION"
```

The probe checks the target version, matches the full client manifest against
`SHA256SUMS` and reads a byte from a CLI archive. If CLI files are missing, update
the installer, repeat `install` with all client files and the original `SHA256SUMS`,
then rerun the probe.

## Test a new node

Enroll the node as Canary in the authority console. Wait for a heartbeat showing the current policy version. On the sender, use a separate `WINDSHARE_CONFIG_FILE` for the test. Pair a restricted relay once with `wind relay onboard <url>`, then run `wind share <small-file> --relay <url>`. On another device, run `wind get <link> --connectivity relay-only` and compare the downloaded file. Test a STUN-only node with a UDP Binding request from outside its network. Choose **Activate** when the intended services work.

Monitor TLS expiry and public UDP STUN reachability externally. On mainland frontend hosts, alert on failures of `windshare-directory.service` and compare the mirror revision with the authority's public directory.

## Official node upgrades

Replace explicit `connections.business` and `business_per_source` settings with
[role limits](../../relay-rust/crates/relay-native/README.md#configuration) before upgrading.
On Nginx hosts, merge [worker limits](nginx-workers.conf.template) into the main Nginx config before upgrading. Budget two Nginx connections per proxied WebSocket plus upgrade and reconnect headroom. Check the active pools in `node_settings_changed`.

Keep node state in `/var/lib/windshare-network`. The candidate's `wsrelay --check-upgrade /etc/windshare-network/node.json` checks configuration and SQLite compatibility while the current node serves traffic. Run it as `windshare-network`. Update the installed helper below before deploying.

Moving from an older schema to **v9** requires a planned rebuild. Drain first, check remaining published shares and pending usage, and record contribution limits. Stop the service and set aside a consistent backup of the relay database with its WAL before starting fresh. Keep the identity file and separate `.console.sqlite`. Reapply contribution limits and verify relay budgets before reopening. A binary rollback across schemas also needs the matching database backup.

Upgrade the authority first. Do not roll it back after it stores `standard_limit`, even if nodes still send `authenticated_limit`. Keep matching builds for signed status v4 and block snapshots. When migrating authority keys from `restriction/*` to `block/*`, recreate the authority Durable Object or re-apply active blocks in place. Install the helper as root on each node and stream a trusted binary with its expected SHA-256.

```sh
sudo install -o root -g root -m 0755 scripts/deploy/network/install-wsrelay.sh \
  /usr/local/sbin/windshare-install-wsrelay
ssh "$SSH_ALIAS" sudo -n /usr/local/sbin/windshare-install-wsrelay \
  "$GIT_COMMIT" "$SHA256" < ./wsrelay-linux-amd64
```

For a planned relay restart, choose **Drain**. Wait for a fresh report with `applied_policy_version == node.policy_version` and use `active_sessions == 0` to choose a quiet moment. Existing shares still accept joins. For urgent repairs, restart directly.

The installer verifies the checksum and runs `--check-upgrade` as the service user. Failure leaves the unit and both release links untouched. After switching `current`, the installer advances `last-healthy` only when systemd runs the target release and loopback health passes. Restart or health failure triggers a verified rollback to `last-healthy` if available, including after an interrupted switch. A healthy install retains three releases.

Before accepting new shares, verify public ingress from outside the host (`curl -fsS https://<node>/.well-known/windshare`), check `journalctl -u windshare-network` for startup or STUN warnings, and confirm a fresh heartbeat in the authority console, then choose **Activate**. When an upgrade changes relay protocol, transport, or STUN behavior, follow up with the external relay or UDP Binding check in [Test a new node](#test-a-new-node).

## Network measurements

During each region's evening peak, collect dated CLI diagnostic exports and
`iperf3 --json` TCP/UDP results from CN-A, CN-B, an overseas vantage point, and home
networks in both zones. Record access ISP, endpoints, loss, throughput, registration
success, and first-join success through the final admitted pair. Keep
`global_pair_covers_mainland=false` until that pair has measured coverage.

On real iOS, iPadOS, and Android devices, record WeChat/QQ versions and verify the
upfront external-browser guide: direct share links should preserve the `#fragment`
through the app's native "Open in Browser" handoff and copy-link fallback, while
preview, file saving, streamed ZIP, WebRTC, and same-origin resume are verified in
the system browser.
