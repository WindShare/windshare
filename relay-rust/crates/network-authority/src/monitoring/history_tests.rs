use super::*;
#[path = "activity_tests.rs"]
mod activity;
#[path = "capacity_tests.rs"]
mod capacity;
#[path = "heartbeat_tests.rs"]
mod heartbeat;
#[path = "performance_tests.rs"]
mod performance;
use crate::monitoring::{History, MINUTE, NodePeak, Operation, Outcome, Range};

const MIDNIGHT: u64 = 50 * DAY_SECONDS;

fn collector() -> History {
    History::default()
}

fn relay(node: u8, at: u64, sessions: u64, bytes: Option<u64>) -> RelaySample {
    RelaySample {
        node: [node; 32],
        reported_at: at,
        previous_reported_at: None,
        created_at: at - 30,
        capacity_mbps: 1,
        active_sessions: sessions,
        resident_shares: sessions + 1,
        peak_5s_egress_bps: None,
        pool_full: None,
        interval: bytes.map(|egress_bytes| LoadInterval {
            egress_bytes,
            seconds: NonZeroU64::new(60).unwrap(),
            admission_refusals: 2,
            connection_refusals: None,
        }),
    }
}

fn commit(history: &mut History, store: &mut Memory, start: u64) {
    let next = history.persist(store, start).unwrap();
    history.committed(next);
}

fn assert_window_read(store: &Memory, prefix: &str, limit: usize) {
    assert!(store.read_counts.borrow().is_empty());
    assert_eq!(*store.scans.borrow(), [(prefix.to_owned(), Some(limit))]);
}

#[test]
fn history_scan_keeps_window_edges_and_gaps_until_the_next_prune() {
    let mut store = Memory::default();
    let mut history = collector();
    history.record(&store, MIDNIGHT, Outcome::AccountCreated);
    commit(&mut history, &mut store, MIDNIGHT);
    for (range, prefix, width, count) in [
        (Range::Hours, "monitor/h/", 3600, 24),
        (Range::Days, "monitor/d/", DAY_SECONDS, 30),
    ] {
        let key = |index| format!("{prefix}{:020}", MIDNIGHT - index * width);
        let valid = store.records[&key(0)].clone();
        // Three expired rows would push the latest valid row past the limit
        // if the scan started at the prefix instead of the UTC boundary.
        for index in 3..=count + 2 {
            store.records.insert(key(index), valid.clone());
        }
        store.records.insert(key(2), "bad".into());
        store.reset_reads();
        let rows = history
            .report(&store, MIDNIGHT, range, None)
            .unwrap()
            .periods;
        assert_eq!(rows[0].start, MIDNIGHT - (count - 1) * width);
        assert!(rows[0].api.is_some());
        let count = usize::try_from(count).unwrap();
        assert_window_read(&store, prefix, count);
        assert_eq!(rows.len(), count);
        assert!(rows[count - 3].api.is_none());
        assert!(rows[count - 2].api.is_none());
        assert_eq!(rows[count - 1].api.as_ref().unwrap().accounts_created, 1);
    }
}

#[test]
fn only_closed_minutes_decide_coverage_even_when_the_open_minute_has_a_rate() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let mut history = collector();
    let read = |history: &History, store: &Memory, offset, node| {
        history
            .report(store, MIDNIGHT + offset, Range::Hours, node)
            .unwrap()
            .periods
            .pop()
            .unwrap()
    };
    assert!(read(&history, store, 5, None).coverage.is_none());
    assert_eq!(read(&history, store, MINUTE, None).observation.collected, 0);
    for minute in 0..10 {
        let at = MIDNIGHT + minute * MINUTE + 50;
        history.record(store, at, Outcome::from(relay(1, at, 1, Some(0))));
        if minute < 8 {
            commit(&mut history, store, MIDNIGHT + minute * MINUTE);
        }
    }
    for offset in [605, 655] {
        if offset == 655 {
            let at = MIDNIGHT + 650;
            history.record(store, at, Outcome::from(relay(1, at, 2, Some(7))));
        }
        for node in [None, Some(&[1; 32])] {
            let row = read(&history, store, offset, node);
            let coverage = row.coverage.unwrap();
            assert_eq!(
                (
                    coverage.observed_minutes,
                    coverage.heartbeat_minutes,
                    coverage.sampled_minutes
                ),
                (10, 10, 10)
            );
            assert_eq!(
                row.relay.unwrap().traffic.unwrap().egress_bytes,
                if offset == 605 { "0" } else { "7" }
            );
        }
    }
    history.record(
        store,
        MIDNIGHT + 12 * MINUTE,
        Outcome::from(relay(1, MIDNIGHT + 12 * MINUTE, 3, Some(1))),
    );
    for node in [None, Some(&[1; 32])] {
        let coverage = read(&history, store, 12 * MINUTE, node).coverage.unwrap();
        assert_eq!(
            (
                coverage.observed_minutes,
                coverage.heartbeat_minutes,
                coverage.sampled_minutes
            ),
            (11, 11, 11)
        );
    }
    let late = MIDNIGHT + 11 * MINUTE;
    history.record(store, late, Outcome::from(relay(1, late, 1, Some(0))));
    commit(&mut history, store, MIDNIGHT + 12 * MINUTE);
    for minute in 13..60 {
        let at = MIDNIGHT + minute * MINUTE;
        history.record(store, at, Outcome::from(relay(1, at, 3, Some(1))));
        commit(&mut history, store, at);
    }
    let mut rows = history
        .report(store, MIDNIGHT + 3600, Range::Hours, None)
        .unwrap()
        .periods;
    assert!(rows.pop().unwrap().coverage.is_none());
    let coverage = rows.pop().unwrap().coverage.unwrap();
    assert_eq!(
        (
            coverage.observed_minutes,
            coverage.heartbeat_minutes,
            coverage.sampled_minutes
        ),
        (60, 60, 60)
    );
}

#[test]
fn comparison_reads_only_one_retained_bucket_and_merges_unflushed_nodes() {
    let mut history = collector();
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let mut store = authority.store;
    for (id, at, bytes) in [
        (4, MIDNIGHT - 1, Some(11)),
        (1, MIDNIGHT, Some(u64::MAX)),
        (2, MIDNIGHT, None),
        (1, MIDNIGHT + MINUTE, Some(8)),
        (3, MIDNIGHT + MINUTE, Some(0)),
    ] {
        history.record(&store, at, Outcome::from(relay(id, at, 1, bytes)));
    }
    commit(&mut history, &mut store, MIDNIGHT - MINUTE);
    commit(&mut history, &mut store, MIDNIGHT);
    let now = MIDNIGHT + MINUTE + 5;
    let writes = store.put_count;
    for (range, width, count) in [(Range::Days, DAY_SECONDS, 30), (Range::Hours, 3600, 24)] {
        for invalid in [MIDNIGHT + 1, MIDNIGHT + width, MIDNIGHT - count * width] {
            assert!(history.compare(&store, now, range, invalid).is_err());
        }
        assert!(
            history
                .compare(&store, now, range, MIDNIGHT - (count - 1) * width)
                .unwrap()
                .is_empty()
        );
        store.reset_reads();
        let rows = history.compare(&store, now, range, MIDNIGHT).unwrap();
        assert_eq!(store.read_counts.borrow().values().sum::<usize>(), 1);
        assert_eq!(rows.len(), 3);
        for id in 1..=3 {
            let row = &rows[&URL_SAFE_NO_PAD.encode([id; 32])];
            store.reset_reads();
            let detail = history
                .report(&store, now, range, Some(&[id; 32]))
                .unwrap()
                .periods
                .pop()
                .unwrap();
            let prefix = match range {
                Range::Hours => "monitor/h/",
                Range::Days => "monitor/d/",
            };
            assert_window_read(&store, prefix, usize::try_from(count).unwrap());
            assert_eq!(
                serde_json::to_value(row).unwrap(),
                serde_json::to_value(detail).unwrap()
            );
        }
    }
    assert_eq!(store.put_count, writes);
}

#[test]
fn crossing_midnight_uses_receipt_time_and_preserves_idle_and_missing_samples() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let mut history = collector();
    let before = relay(1, MIDNIGHT - 1, 5, None);
    let after = relay(1, MIDNIGHT + 1, 0, Some(0));
    for sample in [before, after] {
        let start = history
            .record(store, sample.reported_at, Outcome::from(sample))
            .unwrap();
        commit(&mut history, store, start);
    }
    for range in [Range::Days, Range::Hours] {
        let mut rows = collector()
            .report(store, MIDNIGHT + MINUTE, range, Some(&[1; 32]))
            .unwrap()
            .periods;
        let coverage = rows.last().unwrap().coverage.as_ref().unwrap();
        assert_eq!(
            (coverage.observed_minutes, coverage.sampled_minutes),
            (1, 1)
        );
        let idle = rows.pop().unwrap().relay.unwrap();
        assert_eq!(idle.full_pool_samples, None);
        let traffic = idle.traffic.unwrap();
        assert_eq!(traffic.egress_bytes, "0");
        assert_eq!(traffic.peak_egress_bps, 0);
        assert_eq!(traffic.peak_capacity_mbps, Some(1));
        let missing = rows.pop().unwrap().relay.unwrap();
        assert_eq!(missing.peak_active_sessions, 5);
        assert!(missing.traffic.is_none());
        assert!(rows.pop().unwrap().relay.is_none());
    }
}

#[test]
fn burst_keeps_its_own_capacity_without_inflating_duration_or_fleet_bandwidth() {
    let mut auth = fixture();
    let mut history = collector();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    for id in [1, 2] {
        let mut burst = relay(id, MIDNIGHT, 1, Some(125_000_000));
        burst.peak_5s_egress_bps = Some(200_000_000);
        burst.capacity_mbps = 200;
        history.record(&auth.store, MIDNIGHT, Outcome::from(burst));
    }
    commit(&mut history, &mut auth.store, MIDNIGHT);
    let now = MIDNIGHT + 60;
    let mut resized = relay(1, now, 1, Some(150_000_000));
    resized.capacity_mbps = 400;
    resized.peak_5s_egress_bps = Some(20_000_000);
    history.record(&auth.store, now, Outcome::from(resized));
    commit(&mut history, &mut auth.store, now);
    for range in [Range::Hours, Range::Days] {
        let read = |node| {
            collector()
                .report(&auth.store, now, range, node)
                .unwrap()
                .periods
                .pop()
                .unwrap()
                .relay
                .unwrap()
        };
        let node = read(Some(&[1; 32]));
        assert_eq!(
            node.peak_5s,
            Some(NodePeak {
                bps: 200_000_000,
                capacity_mbps: 200
            })
        );
        let traffic = node.traffic.unwrap();
        assert_eq!(traffic.egress_bytes, "275000000");
        assert_eq!(traffic.average_egress_bps, 18_333_334);
        assert_eq!(traffic.peak_egress_bps, 20_000_000);
        assert_eq!(traffic.peak_capacity_mbps, Some(400));
        assert_eq!(traffic.high_load_seconds, 0);
        let fleet = read(None);
        assert!(fleet.peak_5s.is_none());
        assert_eq!(fleet.traffic.unwrap().peak_egress_bps, 33_333_334);
    }
}

#[test]
fn early_heartbeats_keep_short_windows_separate_from_missing_deltas() {
    let mut history = collector();
    for (id, bps) in [(1, Some(500)), (1, Some(100)), (2, Some(0)), (3, None)] {
        let mut sample = relay(id, MIDNIGHT, 1, None);
        sample.peak_5s_egress_bps = bps;
        history.record(&Memory::default(), MIDNIGHT, Outcome::from(sample));
    }
    for (id, expected) in [(1, Some(500)), (2, Some(0)), (3, None)] {
        let mut rows = history
            .report(&Memory::default(), MIDNIGHT, Range::Hours, Some(&[id; 32]))
            .unwrap()
            .periods;
        assert!(rows.last().unwrap().coverage.is_none());
        let node = rows.pop().unwrap().relay.unwrap();
        assert_eq!(node.peak_5s.map(|peak| peak.bps), expected);
        assert!(node.traffic.is_none());
    }
}

#[test]
fn node_rates_weight_seconds_and_retain_capacity_at_peak() {
    let mut store = Memory::default();
    let mut history = collector();
    let mut first = relay(1, MIDNIGHT, 9, Some(6_000_000));
    first.pool_full = Some(false);
    let mut burst = relay(1, MIDNIGHT + 30, 3, Some(4_500_000));
    burst.interval.as_mut().unwrap().seconds = NonZeroU64::new(30).unwrap();
    burst.pool_full = Some(true);
    let mut resized = relay(1, MIDNIGHT + 90, 1, Some(7_500_000));
    resized.capacity_mbps = 2;
    for sample in [first, burst, resized] {
        history.record(&store, sample.reported_at, Outcome::from(sample));
    }
    commit(&mut history, &mut store, MIDNIGHT);
    let mut rows = history
        .report(&store, MIDNIGHT + 90, Range::Hours, Some(&[1; 32]))
        .unwrap()
        .periods;
    let node = rows.pop().unwrap().relay.unwrap();
    assert_eq!(node.peak_active_sessions, 9);
    assert_eq!(node.peak_resident_shares, 10);
    assert_eq!(node.full_pool_samples, Some(1));
    let traffic = node.traffic.unwrap();
    assert_eq!(traffic.peak_egress_bps, 1_200_000);
    assert_eq!(traffic.peak_capacity_mbps, Some(1));
    assert_eq!(traffic.average_egress_bps, 960_000);
    assert_eq!(traffic.sampled_seconds, 150);
    assert_eq!(traffic.high_load_seconds, 30);
    assert_eq!(traffic.admission_refusals, 6);
}

#[test]
fn listener_deltas_keep_their_own_coverage_across_relays_and_flushes() {
    let mut store = Memory::default();
    let mut history = collector();
    let counts = ConnectionRefusals {
        senders: 8,
        receivers: 0,
        controls: 1,
        public: None,
        attempt_rate: Some(0),
    };
    let late = ConnectionRefusals {
        senders: 0,
        receivers: 3,
        controls: 0,
        public: Some(2),
        attempt_rate: None,
    };
    let now = MIDNIGHT + MINUTE;
    for (node, offset, counters) in [
        (1, 0, Some(counts)),
        (1, 30, Some(late)),
        (2, 30, None),
        (2, MINUTE, Some(counts)),
        (1, MINUTE, None),
    ] {
        let at = MIDNIGHT + offset;
        let mut sample = relay(node, at, 0, Some(0));
        let interval = sample.interval.as_mut().unwrap();
        interval.seconds = NonZeroU64::new(30).unwrap();
        interval.connection_refusals = counters;
        history.record(&store, at, Outcome::from(sample));
    }
    commit(&mut history, &mut store, MIDNIGHT);
    let old = collector()
        .report(&store, now, Range::Hours, Some(&[2; 32]))
        .unwrap()
        .periods
        .pop()
        .unwrap()
        .relay
        .unwrap()
        .traffic
        .unwrap();
    assert_eq!(old.admission_refusals, 2);
    assert!(old.connection_refusals.is_none());
    for committed in [false, true] {
        if committed {
            commit(&mut history, &mut store, now);
        }
        for range in [Range::Hours, Range::Days] {
            let mut rows = history.report(&store, now, range, None).unwrap().periods;
            let traffic = rows.pop().unwrap().relay.unwrap().traffic.unwrap();
            assert_eq!(traffic.sampled_seconds, 150);
            assert_eq!(traffic.admission_refusals, 10);
            let breakdown = traffic.connection_refusals.unwrap();
            assert_eq!(
                serde_json::to_value(breakdown).unwrap(),
                serde_json::json!({
                    "sampled_seconds": 90, "senders": 16, "receivers": 3, "controls": 2,
                    "attempt_rate": {"count": 0, "sampled_seconds": 60},
                    "public": {"count": 2, "sampled_seconds": 30},
                })
            );
            let nodes = history.compare(&store, now, range, MIDNIGHT).unwrap();
            let second = &nodes[&URL_SAFE_NO_PAD.encode([2; 32])];
            let traffic = second.relay.as_ref().unwrap().traffic.as_ref().unwrap();
            assert_eq!(traffic.sampled_seconds, 60);
            let breakdown = traffic.connection_refusals.as_ref().unwrap();
            assert_eq!(breakdown.sampled_seconds, 30);
            assert_eq!(breakdown.senders, 8);
            assert!(breakdown.public.is_none());
        }
    }
    assert_eq!(store.put_count, 6);
}

#[test]
fn fleet_peak_combines_contemporaneous_gauges_and_keeps_all_deltas() {
    let mut authority = fixture();
    for id in [1, 2] {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut authority.store;
    let mut history = collector();
    for (node, offset, sessions, bytes) in [
        (1, 0, 10, 900),
        (1, 30, 2, 300),
        (2, 40, 1, 300),
        (1, 90, 1, 0),
        (2, 100, 6, 750),
    ] {
        let sample = relay(node, MIDNIGHT + offset, sessions, Some(bytes));
        history.record(store, sample.reported_at, Outcome::from(sample));
    }
    let writes = store.put_count;
    let now = MIDNIGHT + 120;
    let pending = history
        .report(store, now, Range::Days, None)
        .unwrap()
        .periods;
    assert_eq!(store.put_count, writes);
    commit(&mut history, store, MIDNIGHT);
    commit(&mut history, store, MIDNIGHT + 60);
    let mut rows = history
        .report(store, now, Range::Days, None)
        .unwrap()
        .periods;
    assert_eq!(
        serde_json::to_value(&pending).unwrap(),
        serde_json::to_value(&rows).unwrap()
    );
    let coverage = rows.last().unwrap().coverage.as_ref().unwrap();
    assert_eq!(
        (coverage.observed_minutes, coverage.sampled_minutes),
        (2, 2)
    );
    let total = rows.pop().unwrap().relay.unwrap();
    assert_eq!(total.peak_active_sessions, 7);
    assert_eq!(total.peak_resident_shares, 9);
    let traffic = total.traffic.unwrap();
    assert_eq!(traffic.peak_egress_bps, 100);
    assert_eq!(traffic.average_egress_bps, 90);
    assert_eq!(traffic.egress_bytes, "2250");
    assert_eq!(traffic.admission_refusals, 10);

    authority.seed_node([3; 32], Zone::Global, "relay");
    history.members_changed(&authority.store, now);
    history.record(
        &authority.store,
        now,
        Outcome::from(relay(2, now, 1, Some(0))),
    );
    let mut rows = history
        .report(&authority.store, now + 60, Range::Hours, None)
        .unwrap()
        .periods;
    let coverage = rows.pop().unwrap().coverage.unwrap();
    assert_eq!(
        (
            coverage.observed_minutes,
            coverage.heartbeat_minutes,
            coverage.sampled_minutes
        ),
        (3, 2, 2)
    );
}

#[test]
fn gauges_without_an_interval_replace_only_their_own_relays_snapshot() {
    let mut authority = fixture();
    for id in [1, 2] {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let mut history = collector();
    for sample in [
        relay(1, MIDNIGHT, 15, Some(750)),
        relay(2, MIDNIGHT + 20, 2, None),
        RelaySample {
            resident_shares: 0,
            ..relay(1, MIDNIGHT + 50, 5, None)
        },
    ] {
        history.record(&authority.store, sample.reported_at, Outcome::from(sample));
    }
    commit(&mut history, &mut authority.store, MIDNIGHT);
    let mut rows = history
        .report(&authority.store, MIDNIGHT + MINUTE, Range::Hours, None)
        .unwrap()
        .periods;
    let coverage = rows.last().unwrap().coverage.as_ref().unwrap();
    assert_eq!(
        (
            coverage.observed_minutes,
            coverage.heartbeat_minutes,
            coverage.sampled_minutes
        ),
        (1, 1, 0)
    );
    let fleet = rows.pop().unwrap().relay.unwrap();
    assert_eq!(
        (fleet.peak_active_sessions, fleet.peak_resident_shares),
        (7, 3)
    );
    let traffic = fleet.traffic.unwrap();
    assert_eq!(traffic.peak_egress_bps, 100);
    assert_eq!(traffic.admission_refusals, 2);
}

#[test]
fn damaged_hour_cannot_block_daily_summaries_or_truncate_wide_totals() {
    let mut store = Memory::default();
    let mut history = collector();
    for node in [1, 2] {
        history.record(
            &store,
            MIDNIGHT,
            Outcome::from(relay(node, MIDNIGHT, 1, Some(u64::MAX))),
        );
    }
    commit(&mut history, &mut store, MIDNIGHT);
    store
        .records
        .insert(format!("monitor/h/{MIDNIGHT:020}"), "corrupt".into());
    let now = MIDNIGHT + 60;
    history.record(&store, now, Outcome::from(relay(1, now, 1, Some(10))));
    commit(&mut history, &mut store, now);
    let mut rows = history
        .report(&store, now, Range::Days, None)
        .unwrap()
        .periods;
    let fleet = rows.pop().unwrap().relay.unwrap();
    assert_eq!(
        fleet.traffic.unwrap().egress_bytes,
        (u128::from(u64::MAX) * 2 + 10).to_string()
    );
}

#[test]
fn daily_registrations_match_open_and_committed_minutes_across_utc_midnight() {
    let mut history = collector();
    let mut store = Memory::default();
    history.record(&store, MIDNIGHT - 1, Outcome::AccountCreated);
    assert!(history.today(&store, MIDNIGHT).unwrap().api.is_none());
    history.record(
        &store,
        MIDNIGHT,
        Outcome::Response(Operation::Register, 200),
    );
    let today = history.today(&store, MIDNIGHT).unwrap();
    assert_eq!(today.api.unwrap().accounts_created, 0);
    assert!(today.relay.is_none());
    history.record(&store, MIDNIGHT, Outcome::AccountCreated);
    commit(&mut history, &mut store, MIDNIGHT);
    let now = MIDNIGHT + MINUTE;
    history.record(&store, now, Outcome::AccountCreated);
    let read = |history: &History, store: &Memory| {
        history
            .today(store, now)
            .unwrap()
            .api
            .unwrap()
            .accounts_created
    };
    assert_eq!(read(&history, &store), 2);
    commit(&mut history, &mut store, now);
    assert_eq!(read(&history, &store), 2);
}

#[test]
fn overview_projects_only_the_current_fleet_day_including_unflushed_minutes() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let mut history = collector();
    let now = MIDNIGHT + 3 * MINUTE;
    for (at, bytes) in [
        (MIDNIGHT - 1, 90_000_000),
        (MIDNIGHT, 0),
        (MIDNIGHT + MINUTE, 7_500_000),
        (now, 15_000_000),
    ] {
        history.record(store, at, Outcome::from(relay(1, at, 2, Some(bytes))));
        history.record(store, at, Outcome::HandlerError(Operation::Login));
    }
    commit(&mut history, store, MIDNIGHT - MINUTE);
    commit(&mut history, store, MIDNIGHT);
    let writes = store.put_count;
    store.reset_reads();
    let today = history.today(store, now).unwrap();
    assert_eq!(store.read_counts.borrow().len(), 1);
    assert_eq!(store.key_reads(&format!("monitor/d/{MIDNIGHT:020}")), 1);
    assert_eq!(store.put_count, writes);
    let last = history
        .report(store, now, Range::Days, None)
        .unwrap()
        .periods
        .pop()
        .unwrap();
    assert_eq!(serde_json::json!(today), serde_json::json!(last));
    assert_eq!(today.start, MIDNIGHT);
    assert_eq!(today.api.unwrap().total.server_errors, 3);
    let coverage = today.coverage.unwrap();
    assert_eq!(
        (
            coverage.observed_minutes,
            coverage.heartbeat_minutes,
            coverage.sampled_minutes
        ),
        (2, 2, 2)
    );
    let traffic = today.relay.unwrap().traffic.unwrap();
    assert_eq!(traffic.egress_bytes, "22500000");
    assert_eq!(traffic.peak_egress_bps, 2_000_000);
    assert_eq!(traffic.high_load_seconds, 120);
}

#[test]
fn api_only_batch_survives_rollback_and_expires_without_heartbeats() {
    let mut history = collector();
    let mut store = Memory::default();
    let start = history
        .record(&store, MIDNIGHT, Outcome::AccountCreated)
        .unwrap();
    for outcome in [
        Outcome::Response(Operation::ApproveDevice, 200),
        Outcome::Response(Operation::Login, 429),
        Outcome::Response(Operation::SetPassword, 503),
        Outcome::HandlerError(Operation::RefreshTicket),
    ] {
        assert_eq!(history.record(&store, MIDNIGHT, outcome), None);
    }
    assert_eq!(store.put_count, 0);
    history.persist(&mut store.clone(), start).unwrap();
    commit(&mut history, &mut store, start);
    assert_eq!(store.put_count, 3);
    let mut rows = collector()
        .report(&store, MIDNIGHT, Range::Hours, None)
        .unwrap()
        .periods;
    assert_eq!(rows.len(), 24);
    let row = rows.pop().unwrap();
    assert_eq!(row.start, MIDNIGHT);
    assert!(row.relay.is_none());
    let api = row.api.unwrap();
    assert_eq!(
        (
            api.total.requests,
            api.accounts_created,
            api.total.rate_limited,
            api.total.server_errors
        ),
        (5, 1, 1, 2)
    );
    let later = start + 30 * DAY_SECONDS;
    let mut history = collector();
    history.record(
        &store,
        later,
        Outcome::Response(Operation::ApproveDevice, 200),
    );
    commit(&mut history, &mut store, later);
    assert_eq!(store.records.len(), 3);
}

#[test]
fn service_counts_match_the_live_window_across_committed_and_open_minutes() {
    let mut history = collector();
    let mut store = Memory::default();
    let now = MIDNIGHT + MINUTE;
    for (at, outcomes) in [
        (
            MIDNIGHT,
            [
                Outcome::AccountCreated,
                Outcome::Response(Operation::SendRegistrationEmail, 503),
                Outcome::Response(Operation::Login, 429),
                Outcome::Response(Operation::RefreshTicket, 503),
                Outcome::Response(Operation::SetPassword, 403),
            ],
        ),
        (
            now,
            [
                Outcome::from(relay(1, now, 0, None)),
                Outcome::Response(Operation::SyncBlocks, 200),
                Outcome::Response(Operation::Login, 428),
                Outcome::HandlerError(Operation::RefreshTicket),
                Outcome::Response(Operation::ApproveDevice, 200),
            ],
        ),
    ] {
        for outcome in outcomes {
            history.record(&store, at, outcome);
        }
        if at == MIDNIGHT {
            commit(&mut history, &mut store, at);
        }
    }
    let live = serde_json::to_value(history.activity(&store, now)).unwrap();
    for committed in [false, true] {
        if committed {
            commit(&mut history, &mut store, now);
        }
        for range in [Range::Hours, Range::Days] {
            let mut rows = history.report(&store, now, range, None).unwrap().periods;
            let api = serde_json::to_value(rows.pop().unwrap().api.unwrap()).unwrap();
            assert_eq!(api["accounts_created"], 1);
            let services = api["services"].as_array().unwrap();
            assert_eq!(services.len(), 6);
            for field in ["requests", "server_errors", "rate_limited"] {
                assert_eq!(api[field], live["total"][field]);
                for (row, expected) in services.iter().zip(live["services"].as_array().unwrap()) {
                    assert_eq!(row["service"], expected["service"]);
                    assert_eq!(row[field], expected[field]);
                }
            }
            let node = history
                .report(&store, now, range, Some(&[1; 32]))
                .unwrap()
                .periods;
            assert!(node.iter().all(|row| row.api.is_none()));
        }
    }
    assert_eq!(store.put_count, 6);
}
