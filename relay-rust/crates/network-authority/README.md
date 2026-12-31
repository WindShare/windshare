# Network authority

The Worker hosts account admission, signed tickets, usage accounting, and the operator
console in one SQLite Durable Object. Clients and nodes use `https://api.ourworld.top`;
`authority.windshare.cc` is its Cloudflare origin. No transfer waits for an authority query.

## Deploy

Generate the signing identity, password pepper, and one-time administrator link on the operator machine:

```text
cargo run --manifest-path relay-rust/Cargo.toml -p windshare-network-authority --bin network-authority-keys -- <private-directory> 1
python scripts/deploy/network-authority.py --prepare-pepper <private-directory>/password.pepper
python scripts/deploy/network-authority.py --api-host <api-host> --prepare-initialization <private-directory>/initialize.token
```

In GitHub Environment `network-authority`, set variables `AUTHORITY_API_HOST`,
`AUTHORITY_WORKER_NAME`, `AUTHORITY_ALLOWED_ORIGINS` and `AUTHORITY_TRUST`
(the entire public `trust-1.json`). Store `online-1.seed` as secret
`AUTHORITY_SIGNING_SEED`, `initialize.token` as `INITIALIZATION_TOKEN`, and
`password.pepper` as `PASSWORD_PEPPER`. Back up `PASSWORD_PEPPER` offline: it
keys every stored password MAC in SQLite, so losing or overwriting it invalidates
all account and administrator passwords. To rotate peppers without lockouts,
prepend a new entry while keeping previous entries (`v2:<new-key>,v1:<old-key>`).
Provide deployment secrets `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID`.
For split DNS also set `AUTHORITY_ORIGIN_HOST`, `AUTHORITY_ZONE` and
`AUTHORITY_TRUSTED_PROXY_IPS`. Set `DIRECTORY_KV_ID` to the shared frontend KV namespace, `DIRECTORY_CERTIFICATE` to the offline-root-signed directory certificate JSON, and secret `DIRECTORY_SIGNING_SEED` to its private key (the generated PEM file or an unpadded base64url Ed25519 seed). Use the [directory key ceremony](../../../deploy/network/README.md) for this separate signing generation.

Run **Deploy network authority**, open the saved initialization link and choose
administrator credentials. Set repository variable `NETWORK_AUTHORITY_ENABLED=true`
for subsequent default-branch deployments. Keep the Worker name and environment
stable. Keep `root.seed` offline. Rotate the certificate and online seed together
using a higher generation. Certificates last at most 180 days.

Provision `api.ourworld.top` as a Cloudflare SaaS custom hostname on `windshare.cc`,
using the existing zone fallback. The helper installs its exact Worker route and the
origin custom domain. See [Cloudflare routing](https://developers.cloudflare.com/cloudflare-for-platforms/cloudflare-for-saas/start/advanced-settings/worker-as-origin/).
Mainland DNS points to trusted API ingress hosts; use the
[ingress templates](../../../deploy/network/authority.Caddyfile.template) and
[DNS-01 certificate renewal](../../../deploy/network/operations.md#certificate-renewal). Pass their outbound IPs in `--trusted-proxy-ips` so the Worker
can apply source limits to original clients.

### Verification email

1. [Onboard a sending domain](https://developers.cloudflare.com/email-service/get-started/send-emails/) in Cloudflare Email Sending. Public registration requires Workers Paid. Free accounts can send only to verified destinations.
2. Set the `network-authority` environment variable `EMAIL_FROM` (e.g. `noreply@windshare.cc`) and run **Deploy network authority**. This creates the native `EMAIL` binding restricted to that sender. Leave the variable unset to deploy without email.
3. Under **Policy → Test public delivery**, enter a supported inbox that accepts plus tags (e.g. Gmail). Confirm the code sent to a fresh alias. Each test counts against the original inbox’s verification email limit without changing an account.

Profile codes only require a configured sender. Registration codes require a fresh inbox check after switching senders or a confirmed plan, domain, sender or account block. **Policy** shows the active block separately from the last check and send failure. Delivery policy refusals, address suppressions, timeouts and temporary limits allow a retry without revalidation. Existing user codes remain valid.

Registration and profile changes share the [recipient allowlist](src/profile/mailbox.rs) and delivery limits. Extend the list with comma-separated `EXTRA_EMAIL_DOMAINS`. Removing a domain blocks new codes and pending email changes to that domain. Existing registration codes and retries of completed changes still work.

Six-digit codes expire after 15 minutes. Verifying a known mailbox at registration restores its account on the new device, preserving allowance and blocks.

Delivery preserves the local part as entered. Recovery and recipient limits ignore ASCII case. Built-in domains and explicitly enabled `pm.me` and `protonmail.ch` ignore `+tags`. Gmail and Googlemail share one domain and ignore dots. Proton ignores `.`, `-` and `_` within each domain. On other added domains, tags and punctuation distinguish accounts and delivery limits.

## Enroll and publish

1. In **Nodes → Add node**, enter the public HTTPS origin. The setup command configures a freshly provisioned host with the authority URL, issuer and certificate. Existing nodes can set `node.authority` and `node.access.trusted_issuers` directly.
2. Inspect the signed descriptor, confirm the alias, location, roles and capacity, and enroll. The authority verifies the issuer and authority origin, binds the alias permanently and signs the directory with the new node listed as **Canary**. Submitting the same settings again preserves its state and directory revision.
3. Wait for a heartbeat confirming the policy, [test the advertised services](../../../deploy/network/operations.md#test-a-new-node), then choose **Activate**. A Canary can fill a vacant registration slot or take over when all initial Active candidates fail before link publication.

The authority serves the signed head at `/.well-known/windshare-network`. A transaction records directory changes before delivery to KV. The console shows directory and certificate expiry, the current revision’s KV write time or pending delivery, and consecutive write failures. **KV sync status unavailable** means the console could not read the delivery record. Once fast retries run out, the hourly reconciliation still repairs KV and renews the 90-day directory near expiry. See the [directory export guide](../../../deploy/network/README.md) for Git history and embedded releases.

## Fleet operations

**Drain** stops fresh relay registrations while existing shares can resume and accept receivers. **Disable** withdraws all advertised services. **Remove** retires a disabled node and retains its policy version and permanent alias. Disable and removal require a fresh confirmation of the current policy and zero resident shares, or an explicit early cutoff. Activate can restore a Canary, draining or disabled node. STUN-only nodes always refuse new relay registrations.

**Overview** shows current load, incidents over 24 UTC hours and UTC-day totals. New accounts exclude retries and recovery.

**Node load** ranks up to three relays by time above 80% over those hours, breaking ties by peak utilization at the sampled capacity. Select a relay to inspect its peak hour. A burst alone adds no high-load time. A dash means no valid heartbeat interval.

**Live** covers 15 UTC minutes including the open minute. Closed samples survive a restart. Missing minutes stay blank. An API failure stays red for one minute, then amber until two later successes on the same operation or expiry from the window. Select an error or a 429 peak to inspect service counts in local time. Admin traffic and edge rejections are excluded.

**Network trends** covers 24 UTC hours or 30 UTC days. Timeouts count seconds beyond 180 seconds without a heartbeat. The next closed sample assigns confirmed silence to the UTC periods it spans. Fleet highlights rank periods by affected relays, then longest per-relay total, then recency. A relay shows both its range total and peak period. A dash means unknown.

Relay peaks use the higher of the 5-second and heartbeat averages. Fleet peaks use concurrent minute totals of heartbeat averages. High load sums node time above 80% capacity. Egress includes anonymous traffic. Admission and connection refusals are independent counters.

Monitoring saves the open minute and replays heartbeats from existing node rows after sleep. Bursts share a trailing write within five seconds. The next request or hourly maintenance rolls closed minutes into live, hourly and daily history in a separate transaction. Idle minutes schedule no work. A forced restart can lose uncommitted samples. Re-enabling a relay resets its clock.

When upgrading to this history format, reload open consoles. Charts start from new samples. Accounts and usage records are unchanged.

**Cloudflare Free** estimates account-wide row and duration budgets since midnight UTC. Raw invocations exclude billing adjustments for WebSockets. On-demand queries are cached for five minutes.

To enable queries, set the optional deployment secret `ANALYTICS_READ_TOKEN` with Analytics Read access limited to `CLOUDFLARE_ACCOUNT_ID`. Remove the deployment secret and redeploy to stop queries. To retire the credentials, also revoke the token and delete the Worker's `ANALYTICS_READ_TOKEN` and `ANALYTICS_ACCOUNT_ID` secrets.

**Official relay usage** shows seven UTC days, with up to 30 days in **History**. It counts recorded bytes and distinct accounts with positive charges, excluding direct and anonymous traffic. Late reports update the original day. Pruned days are unavailable.

Visible node views refresh every minute and flag heartbeats older than three minutes. After a node change, the console rechecks pending KV delivery after about 3 seconds and, if still pending, once more 10 seconds later. **Active relays accepting shares** counts listed Active relays whose latest fresh heartbeat confirms the current admission policy. Zone totals include draining relays. Expand for Canaries and load. **Recent refusals** sums rejections between each relay’s last two valid heartbeats. **Pool pressure** indicates current occupancy at a limit. For binary updates, follow the [host upgrade procedure](../../../deploy/network/operations.md#official-node-upgrades).

Upgrade the authority before relays. Older builds reject signed status reports with new fields. Nodes pull versioned blocks and a 48-hour revocation log independently. After longer outages they check resident credentials against permanent revocations. Moving blocks from `restriction/*` to `block/*` drops prior blocks on an in-place Durable Object upgrade (recreate the DO or re-apply active blocks). Pre-v1.0 schema changes to credentials, node records or email bindings require a fresh authority Durable Object and administrator initialization. This includes upgrades from profiles that stored only an email string. Bundled `deploy/network/release.json` and `history/` restore the signed directory and alias ledger. Clear the local access cache on nodes with a higher cached `policy.version`, `block_version` or `revocation_seq`.

## Operations

The console controls registration policy, PoW difficulty,
daily data and contention priority limits, node admission, and share/account blocks. Under the default
`by_account_count` policy, new accounts switch from automatic to proof of work
after 1,000 accounts and to email verification after 4,000. Both milestones prompt a capacity review.
If email is required and the sender is missing or unverified, new registrations pause.
Policy changes preserve existing logins and unexpired codes. A verified mailbox still recovers its account. Select **Proof of work** to admit new accounts without email.
Use **Community** to sample community nodes currently observed by enrolled official Gossip seeds (read-only, on demand, without Durable Object writes).
Filtering by seed selects nodes it observed. Each row shows the newest announcement across all sampled seeds, including its self-reported version when available.
Use **Accounts** to find an account by ID or username and inspect its daily usage.
**Restrictions** manages active account and share restrictions.

Tickets last 12 hours. Entitlements last five minutes and apply to one UTC day.
Accounts receive 10 minutes of priority time by default. Overlapping service counts
once per UTC day. Only the daily total is rounded down to whole seconds. Dense
days compact the smallest gaps once the per-day interval cap is reached, so late
service in compacted gaps is free. Compaction never charges idle time.

Nodes move to Standard on local exhaustion. Exhausted data or stale entitlements
give Lowest. Compare `governor_priority_estimate_exhausted`
(`estimated_at_ms`), `account_allowance_exhausted` (`observed_at`, seconds) and
`governor_principal_reclassified` (`applied_at`, seconds) by issuer, account and day.
Usage retries preserve batch IDs and accounting days across restarts.
Revocations and blocks persist until an explicit newer decision.

Deploy matching relay and authority builds for node usage v3 (`priority_intervals_ms`). Drain
old usage outboxes first. The millisecond ledger requires fresh daily usage
records.

New registrations and account recovery by email share the console's per-source
and network-wide quotas. Retries for an issued device use no additional slot.
At the edge, `POST /v1/accounts` uses only `REGISTRATION_REQUESTS` per source
and location, including retries. Other operations use separate buckets in
`AUTHORITY_BURSTS`. Each binding's period sets its edge `Retry-After` header.

PoW difficulty changes apply to new challenges. Each challenge keeps its issued
difficulty for 15 minutes, including across network changes and restarts, while
PoW is required and the signing pepper is retained. Verification is stateless.
In-memory source and network limits pace new challenges without reserving
registration slots. Restarting clears these counters and retry hints.

PoW defaults to 28 bits, about 16 seconds at 16M attempts/s. Calibrate with
`go test ./engine/account -run '^$' -bench BenchmarkProofAttempt`; difficulty
remains operator-controlled. Run `make rust vectors web` for shared contracts and hosts.

From the repository root, run `node relay-rust/crates/network-authority/tests/run.mjs` with `worker-build` and the relay-cloudflare npm dependencies installed. It builds the isolated test Worker and exercises signed discovery, enrollment, management and KV retries with Miniflare.
