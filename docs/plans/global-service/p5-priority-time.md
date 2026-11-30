# P5 — Contention priority time

Part of the [Global Network Plan](global-network.md#6-phases).

Official accounts receive a daily contention priority allowance (10 minutes / 600 s per UTC day by default). Idle official capacity remains free; priority time is debited only while the account is actually served ahead of waiting lower-class traffic, using the cross-node union of reported intervals.

## Entitlement and class model

- **Extend `Class` (`relay-rust/crates/relay-access/src/entitlement.rs`)**: `Lowest < Standard < Priority < Owner`.
- **Native entitlement snapshot (`relay-access/src/entitlement.rs`, `relay-access/src/ticket.rs`, `core/serviceauthority/ticket.go`)**:
  - Add `remaining_priority_seconds: u64` beside `remaining_bytes: u64` in `Entitlement` and its CBOR ticket encoding; update shared Go↔Rust contract vectors (`core/testvectors/`).
  - Model `Allowance` without overlapping flags:
    - `Available`: fresh, `remaining_bytes > 0`, `remaining_priority_seconds > 0` → `Class::Priority`.
    - `PrioritySpent`: fresh, `remaining_bytes > 0`, `remaining_priority_seconds == 0` → `Class::Standard`.
    - `Spent`: fresh, `remaining_bytes == 0` → `Class::Lowest`.
    - `Stale`: expired or wrong UTC day → `Class::Lowest`.
- **Node quota storage (`relay-native/src/node/access/quota.rs`, `storage/access_control/quotas.rs`)**:
  - Persist `remaining_priority_seconds` alongside `remaining_bytes` in `access_quotas` (bump schema cleanly). Clear both fields on `valid_until` expiry while retaining `(day, version, valid_until)` as the monotonic anti-rollback watermark.

## Governor scheduling and contention metering

- **Three-tier public WFQ (`relay-access/src/governor.rs`)**:
  - Keep `Class::Owner` strict preemption above all public classes.
  - Generalize `PublicClass` to `[Priority, Standard, Lowest]` with a dedicated `priority` `ClassQueue` and byte-weighted virtual-time costs (`Priority` strongly weighted over `Standard`, `Standard` over `Lowest`) so congested bandwidth favors `Priority` while leaving small non-starving slices for `Standard` and `Lowest` signaling/browsing without per-session Sybil amplification.
  - Preserve per-principal then per-session fairness inside each class.
- **Exact contention charging (`relay-native/src/node/governor/`, `relay-native/src/node/usage/`)**:
  - Record priority usage for an `Attribution::Account` granted in `Class::Priority` only when the node is actively capacity-paced **and** at least one lower public class (`Standard` or `Lowest`) currently has ready, writer-admissible demand waiting in the scheduler. Uncontended transfers, unpaced nodes, and remote-receiver write backpressure never consume priority time.
  - Coalesce contended grants per `(Issuer, AccountId, day)` into 1-second resolution half-open UTC intervals `[start, end)` split across UTC midnight (`DAY_SECONDS`), merging adjacent ticks within a small contiguity gap (1–2 s) and capping interval count per account per batch.
  - Extend `PendingUsage::is_due` (`relay-native/src/node/usage/mod.rs`) so non-empty priority intervals flush on the normal report cadence even when forwarded bytes stay below `MICRO_USAGE_FLUSH_BYTES`.

## Usage wire contract and authority interval union

- **Signed usage batch (`relay-access/src/usage.rs`, `relay-native/src/node/usage/outbox.rs`)**:
  - Add bounded, sorted, disjoint `priority_intervals: Vec<TimeInterval>` (`start < end`, inside `[day * DAY_SECONDS, (day + 1) * DAY_SECONDS]`, `end <= created_at + CLOCK_SKEW`) to `UsageRecord`, allowing records with `bytes > 0 || !priority_intervals.is_empty()`.
  - Reuse the existing per-node SQLite outbox and monotonic `seq` cursor (`UsageCursor`) for idempotent retries across restarts and outages without extra HTTP round trips.
- **Authority accounting (`relay-rust/crates/network-authority`)**:
  - Add `daily_priority_seconds: u64` (default `600`) to `Settings` / `SettingsChanges` (`model.rs`). Generalize `DAILY_BYTES_VERSION_KEY` into a single global allowance-policy revision incremented whenever `daily_bytes` or `daily_priority_seconds` changes.
  - Extend `DailyUsageRecord` (`accounts.rs`, stored inside the existing `usage/<account>/<day>` row—zero extra DO SQLite row writes) with canonical merged disjoint `priority_intervals` and cached `priority_seconds` (capped at `DAY_SECONDS`).
  - On `charge_usage` (`usage.rs`), union incoming intervals with stored intervals via a pure sweep-line merge (so concurrent use across multiple official nodes debits wall-clock union time once), bound stored interval count by coalescing smallest gaps once past a safety cap (or stop appending after exhaustion while allowance ceiling is unchanged), and increment the per-account record `version`.
  - Compute `remaining_priority_seconds = daily_priority_seconds.saturating_sub(usage.priority_seconds)` in `EntitlementPolicy::evaluate`.

## Console and client surfacing

- **Network console (`consoles/network/`)**:
  - Policy page (`settings.tsx`): configure daily priority minutes (`daily_priority_seconds`).
  - Accounts list and detail (`accounts.tsx`): show today's priority time used / limit and recent daily priority time alongside relayed bytes.
- **Engine, host, CLI, and desktop (`engine/account`, `host/desktop`, `cmd/wind`, `desktop/`)**:
  - Propagate `remaining_priority_seconds` and `Allowance::PrioritySpent` (`priority_spent`) through `account.Snapshot` and `AccountView`.
  - Surface remaining priority time cleanly in desktop `Settings -> Account` and `wind account status`; distinguish `priority_spent` (normal daily traffic remains, yields under contention) from `spent` (daily traffic exhausted) and `stale`, keeping labels self-explanatory.

## Observability and validation

- **Traces**:
  - Relay node: `priority_intervals_flushed` (node, account, day, interval count, seconds) and `governor_principal_reclassified` covering `Priority <-> Standard <-> Lowest`.
  - Authority: `account_priority_debited` (node, batch, account, day, reported seconds, merged delta seconds, total priority seconds, remaining priority seconds).
- **Tests**:
  - `relay-access`: 3-class WFQ ratios and starvation freedom, `Allowance` classification table, interval validation, CBOR ticket & Go↔Rust contract vector parity.
  - `relay-native`: contended vs idle/unpaced/writer-stalled charging, UTC midnight splitting, SQLite quota round-trip, outbox idempotency.
  - `network-authority`: multi-node overlapping interval union, out-of-order/late-day batches, policy revision invalidation.
