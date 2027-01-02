# Native relay host

Run `wsrelay --config node.json` (or `wsrelay --version` to inspect its embedded build identity). Local `cargo build` binaries report `wsrelay unstamped` intentionally so Cargo incremental builds stay independent of Git state; release and deploy scripts stamp builds via `WINDSHARE_BUILD_COMMIT` plus optional `WINDSHARE_BUILD_RELEASE` (`vX.Y.Z`) and `WINDSHARE_BUILD_DIRTY`. Copy the [example](../../../deploy/wsrelay/node.example.json),
set the public WebSocket endpoint and browser origins, and terminate TLS
at a reverse proxy. Relative database and identity paths resolve beside the config.
A wildcard listen address requires an explicit endpoint. Copy `relay_url` from
the startup JSON or `/.well-known/windshare` into `wind relay add <url>`.
On HTTPS deployments, open the one-time initialization link, set the admin password
and approve the device code. Guests can use `wind relay add <url> --anonymous`.
For headless HTTP deployments, the first start prints the owner access key.

For short-code pickup, proxy `/v2/pairing/sender` and `/v2/pairing/join`
as WebSockets under the same mount as `/v2/ws`. The origin's
`/.well-known/windshare` maps frontend mounts to same-origin service paths.
The node advertises its own mount by default. For a separate frontend at
`/files/p`, include `"pairing":{"/files":"/node/v2/pairing"}` in that document.
Use `"/"` for the root frontend. Missing entries disable pickup for that mount.

Both sockets use the configured origins and trusted proxy. Senders use a
locally authorized key or the node's anonymous policy. Receivers need no credentials.
Leases live in memory.
Pairing has separate connection and traffic limits and counts toward the
node's monthly cap. Check `pairing_capacity` for available sockets per role.

Back up the Ed25519 identity, relay SQLite database and its sibling `.console.sqlite`
using a consistent SQLite backup. The console stores sessions, per-device installation
receipts and revocations. Owner-approved devices share owner priority. Devices approved
through a service account use that account's allowance and receive a key scoped to this node. The console can issue a service key for a separate principal. Revoking a key
also stops its active shares on this node. One host
owns each database. Configuration changes preserve its endpoint identity and retained STOP
receipts. JSON readiness goes to stdout and traces go to stderr.

`node_load_summary` counts raw transport errors, including receiver exits and
one-shot STOP cleanup. A receiver reset alone cannot establish transfer failure.
`active_sessions_disconnected_total` also includes page exits and path switches.
JOIN misses include all JOIN decisions mapped to `NotFound`. Sender loss affecting
active sessions has a separate WARN budget from receiver disconnects.

For every upgraded connection's `connection_ended` event, set
`RUST_LOG=info,windshare_relay_native::connection::observation::report=debug`.
Global DEBUG can log peer close text through dependencies. Correlate by node,
generation and connection ID. `writer_drained` describes local writes only.

## Configuration

- `listen`, `endpoint`, `database`, `identity_file`: listener and durable identity.
- `origins`: `{"kind":"native"}`, `{"kind":"public"}`, or an `allowlist` with
  exact HTTP(S) `origins` and optional `allow_localhost`. Origin policy is separate
  from sender authorization.
- `proxy`: optional `{"peers":["127.0.0.1","::1"],"header":"CF-Connecting-IP"}`.
  Only these socket peers may supply a source IP. They must overwrite the header with one valid IP.
  Without this setting, clients behind a proxy share its source limits.
- Per 60-second window, admin login allows 12 attempts per source and 48 per node.
  New device pairings allow 30 per source and 120 per node. Each IPv4 address or IPv6
  `/64` shares one source allowance. Retrying an existing pairing costs no additional slot.
- `connections` has independent sender, receiver and control pools. Base limits
  are `senders` 512, `receivers` 256 and `controls` 32. Self-hosted defaults
  grow with the automatic public limit to at least 100%, 50% and 6.25% of it,
  respectively. Set individual fields to override them and restart the relay.
  Per-IP limits are `senders_per_source` (128), `receivers_per_source` (128) and
  `controls_per_source` (8). Replace the former `business` settings before restart.
  The three capacity tiers are anonymous, standard and owner. A non-anonymous
  share grants visitors standard handshake capacity. Only a valid owner key
  unlocks the owner handshake reserve. Sender and receiver slots follow the
  share’s tier. STOP and RESUME use share proofs. A direct 503 with
  `WindShare-Admission: owner-reserve` permits one extra upgrade per attempt
  with a configured local key. The relay omits this hint for known non-owner
  shares. Clients prioritize STOP over concurrent reconnects.
  Matching live sender resumes
  (including across source IPs when destination per-IP capacity allows)
  get a bounded temporary sender overlap (up to 1/8, rounded up, of each sender
  limit: global, per IP, and public) without consuming control/STOP slots or
  eroding reserved receiver headroom. If fronting `wsrelay` with Nginx, raise
  `worker_connections` and `worker_rlimit_nofile` to cover two connections per
  proxied WebSocket plus upgrade and reconnect headroom.
- `stun`: `udp_addresses`, optional `admin_address`, and `limits`;
  see [STUN](../../../docs/stun.md).
- `node` sets services, locality hints, STUN endpoints, optional monthly billing
  budget and up to 16 untrusted `bootstrap_nodes`. The monthly budget counts all
  WebSocket egress on the UTC billing cycle. Anonymous admission defaults on
  unless `node.access.anonymous` is set to `false`.
- Self-hosted contribution lives in SQLite. Edit it in the native console.
  The defaults allow `relay_budget / 60` per UTC day when a monthly `relay_budget`
  is configured (20 GiB per UTC day otherwise), unlimited public bandwidth (with
  dynamic owner preemption), and an automatic public connection limit. Clear
  the field to restore automatic sizing. Saved numbers (including 64) stay fixed.
  A quarter of the public limit (rounded up) is protected for recipients.
  `node.ceiling` can bound `daily_bytes`, `bytes_per_second` and `connections`.
  Owner traffic bypasses public pacing and the public daily budget.
- At startup, Linux and Windows select a power of two from 64 to 4,096,
  budgeting 2 MiB per public connection. Linux applies the lowest valid cgroup
  memory limit (including zero) and budgets two open files per connection.
  If startup logs `relay_cgroup_memory_limit_invalid`, check `relay_capacity_defaults`.
  With no other limit, sizing can use host memory. Set `node.ceiling.connections`
  to cap public connections. Unknown host memory defaults to 64.
  The console accepts overrides of at least 2. Role pools
  and per-source limits still apply. Authority nodes retain the base limits.
- `node.access` sets credentials, trusted issuers and share limits.
  `max_resident_shares` defaults to 1,024 or twice the automatic public limit,
  whichever is larger. It includes and must exceed `owner_reserved_shares`
  (32). Reducing the limit on reload or restart preserves existing shares
  and blocks new ones until space opens. `shares_per_principal` (16) and
  connection limits apply separately.
  New anonymous shares from one IPv4 address or IPv6 `/64` can use up to a
  quarter of the anonymous admission limit (rounded up).
  The original source keeps the charge through reconnects and the 60-second
  grace period. After a restart, the first successful sender resume restores it.
- The console allows 1,000 active credentials. Account-approved devices can occupy
  up to 990. Owner-approved devices and service keys can use all available slots.
  At the account limit, revoke an account device to make room for another.
- `node.authority`: official usage endpoint and issuer; see
  [Authority setup](../network-authority/README.md). Local owners require no authority.

Node settings reload from the same file. Listener, storage, identity and reporting
authority changes require restart. Unknown fields and invalid policies fail validation.

## Runtime

`/.well-known/windshare` publishes the five-minute signed node descriptor. `/discovery/v1/peers` exchanges separately signed, one-day gossip records.
Contributing nodes may include a public `software_version` hint in Gossip. Missing or unrecognized versions do not affect discovery.
`/healthz` reports
HTTP liveness independently of relay capacity; UDP STUN has its own private health
endpoint. Ctrl-C or SIGTERM joins relay, reporter and STUN teardown.

Owners preempt public traffic. During congestion the governor shares public bandwidth
between Priority, Standard and Lowest at a 30:5:1 ratio, then fairly across principals
and sessions. Local service keys receive Priority. Idle capacity is shared.

Official accounts spend priority time only during saturated competition with another
principal. Metering starts once an account actually claims a send permit, stays
continuous across normal rotation and bounded writer handoffs, and stops immediately
on pauses, blocked writers or scheduler stalls. Queueing and unclaimed reservations
are free. After 150 ms of service the entire burst counts; a quiet second separates
bursts.

The governor tracks a lightweight per-account estimate of unreflected local
priority spend alongside the latest authority balance. Authority balance drops
offset local spend first (so concurrent transfers across multiple relays do not
double-count), and any residual in-flight estimate self-heals once the outbox
drains and a fresh authority snapshot is applied. Local or confirmed priority
exhaustion gives Standard. Exhausted data or a stale allowance gives Lowest.
Registration logs show `policy_class`. Governor logs show `effective_class`,
`authority_allowance` and `reason`.
Completed socket writes count toward daily data. Blocks and revocations
govern access.

The reporter flushes due usage every minute. With a backlog it waits five seconds
after each successful reply. Failures back off independently. The `usage_backlog`
event reports head age, batch count and stored record bytes. With `truncated=true`,
counts and bytes cover only the first 64 queued batches.

REGISTER acknowledgements follow committed SQLite receipts. STOP intent survives restart through cleanup.
The relay retains the final receipt for 24 hours and reclaims expired rows in batches.
Run the candidate's `wsrelay --check-upgrade node.json` as the service user before restarting.
It checks configuration, SQLite schema, endpoint and generation without reserving the host lease.
`--check-config` checks configuration alone. Moving from an older schema to v9 requires a
[planned rebuild](../../../deploy/network/operations.md#official-node-upgrades), resetting
local contribution policy and relay budgets. Keep the identity file and `.console.sqlite`. Deploy matching
authority and node builds for signed status v4, block snapshots and incremental credential revocations.
Unsubmitted frames are discarded on closure;
already submitted bytes may still arrive. Slow socket writes cannot block share actors.

`make rust` covers protocol, persistence, fair scheduling, admission, usage, HTTP/STUN,
fault-injected teardown and Go-client process interop. From `relay-rust/`, run
`cargo test -p windshare-relay-native tcp_contention -- --ignored --nocapture`
to measure public egress with an idle, bulk or receiver-limited owner.
