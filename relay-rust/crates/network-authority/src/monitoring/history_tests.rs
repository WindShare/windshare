use super::*;
use crate::monitoring::{Activity, History, MINUTE, NodePeak, Outcome, Range, Service};

const MIDNIGHT: u64 = 50 * DAY_SECONDS;

fn relay(node: u8, at: u64, sessions: u64, bytes: Option<u64>) -> RelaySample {
    RelaySample {
        node: [node; 32],
        reported_at: at,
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
    history.persist(store, start).unwrap();
    history.finish(start, true);
}

#[test]
fn crossing_midnight_uses_receipt_time_and_preserves_idle_and_missing_samples() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let mut history = History::default();
    let before = relay(1, MIDNIGHT - 1, 5, None);
    let after = relay(1, MIDNIGHT + 1, 0, Some(0));
    for sample in [before, after] {
        let start = history
            .record(sample.reported_at, Outcome::RelayStatus(sample))
            .unwrap();
        commit(&mut history, store, start);
    }
    for range in [Range::Days, Range::Hours] {
        let mut rows = History::default()
            .report(store, MIDNIGHT + 2, range, Some(&[1; 32]))
            .unwrap();
        let idle = rows.pop().unwrap().relay.unwrap();
        assert_eq!(idle.complete_minutes, 1);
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
    let mut history = History::default();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
        let mut burst = relay(id, MIDNIGHT, 1, Some(125_000_000));
        burst.peak_5s_egress_bps = Some(200_000_000);
        burst.capacity_mbps = 200;
        history.record(MIDNIGHT, Outcome::RelayStatus(burst));
    }
    commit(&mut history, &mut auth.store, MIDNIGHT);
    let now = MIDNIGHT + 60;
    let mut resized = relay(1, now, 1, Some(150_000_000));
    resized.capacity_mbps = 400;
    resized.peak_5s_egress_bps = Some(20_000_000);
    history.record(now, Outcome::RelayStatus(resized));
    commit(&mut history, &mut auth.store, now);
    for range in [Range::Hours, Range::Days] {
        let read = |node| {
            History::default()
                .report(&auth.store, now, range, node)
                .unwrap()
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
    let mut history = History::default();
    for (id, bps) in [(1, Some(500)), (1, Some(100)), (2, Some(0)), (3, None)] {
        let mut sample = relay(id, MIDNIGHT, 1, None);
        sample.peak_5s_egress_bps = bps;
        history.record(MIDNIGHT, Outcome::RelayStatus(sample));
    }
    for (id, expected) in [(1, Some(500)), (2, Some(0)), (3, None)] {
        let mut rows = history
            .report(&Memory::default(), MIDNIGHT, Range::Hours, Some(&[id; 32]))
            .unwrap();
        let node = rows.pop().unwrap().relay.unwrap();
        assert_eq!(node.peak_5s.map(|peak| peak.bps), expected);
        assert!(node.traffic.is_none());
        assert_eq!(node.complete_minutes, 0);
    }
}

#[test]
fn node_rates_weight_seconds_and_retain_capacity_at_peak() {
    let mut store = Memory::default();
    let mut history = History::default();
    let mut first = relay(1, MIDNIGHT, 9, Some(6_000_000));
    first.pool_full = Some(false);
    let mut burst = relay(1, MIDNIGHT + 30, 3, Some(4_500_000));
    burst.interval.as_mut().unwrap().seconds = NonZeroU64::new(30).unwrap();
    burst.pool_full = Some(true);
    let mut resized = relay(1, MIDNIGHT + 90, 1, Some(7_500_000));
    resized.capacity_mbps = 2;
    for sample in [first, burst, resized] {
        history.record(sample.reported_at, Outcome::RelayStatus(sample));
    }
    commit(&mut history, &mut store, MIDNIGHT);
    let mut rows = history
        .report(&store, MIDNIGHT + 90, Range::Hours, Some(&[1; 32]))
        .unwrap();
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
fn fleet_peak_combines_contemporaneous_gauges_and_keeps_all_deltas() {
    let mut authority = fixture();
    for id in [1, 2] {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut authority.store;
    let mut history = History::default();
    for (node, offset, sessions, bytes) in [
        (1, 0, 10, 900),
        (1, 30, 2, 300),
        (2, 40, 1, 300),
        (1, 90, 1, 0),
        (2, 100, 6, 750),
    ] {
        let sample = relay(node, MIDNIGHT + offset, sessions, Some(bytes));
        history.record(sample.reported_at, Outcome::RelayStatus(sample));
    }
    let writes = store.put_count;
    let now = MIDNIGHT + 110;
    let pending = history.report(store, now, Range::Days, None).unwrap();
    assert_eq!(store.put_count, writes);
    commit(&mut history, store, MIDNIGHT);
    commit(&mut history, store, MIDNIGHT + 60);
    let mut rows = history.report(store, now, Range::Days, None).unwrap();
    assert_eq!(
        serde_json::to_value(&pending).unwrap(),
        serde_json::to_value(&rows).unwrap()
    );
    let total = rows.pop().unwrap().relay.unwrap();
    assert_eq!(total.peak_active_sessions, 7);
    assert_eq!(total.peak_resident_shares, 9);
    assert_eq!(total.complete_minutes, 2);
    let traffic = total.traffic.unwrap();
    assert_eq!(traffic.peak_egress_bps, 100);
    assert_eq!(traffic.average_egress_bps, 90);
    assert_eq!(traffic.egress_bytes, "2250");
    assert_eq!(traffic.admission_refusals, 10);

    authority.seed_node([3; 32], Zone::Global, "relay");
    history.invalidate_roster();
    history.record(
        now + 60,
        Outcome::RelayStatus(relay(2, now + 60, 1, Some(0))),
    );
    let mut rows = history
        .report(&authority.store, now + 60, Range::Hours, None)
        .unwrap();
    let total = rows.pop().unwrap().relay.unwrap();
    assert_eq!((total.complete_minutes, total.elapsed_minutes), (2, 3));
}

#[test]
fn gauges_without_an_interval_replace_only_their_own_relays_snapshot() {
    let mut authority = fixture();
    for id in [1, 2] {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let mut history = History::default();
    for sample in [
        relay(1, MIDNIGHT, 15, Some(750)),
        relay(2, MIDNIGHT + 20, 2, None),
        RelaySample {
            resident_shares: 0,
            ..relay(1, MIDNIGHT + 50, 5, None)
        },
    ] {
        history.record(sample.reported_at, Outcome::RelayStatus(sample));
    }
    commit(&mut history, &mut authority.store, MIDNIGHT);
    let mut rows = history
        .report(&authority.store, MIDNIGHT + 59, Range::Hours, None)
        .unwrap();
    let fleet = rows.pop().unwrap().relay.unwrap();
    assert_eq!(
        (fleet.peak_active_sessions, fleet.peak_resident_shares),
        (7, 3)
    );
    assert_eq!(fleet.complete_minutes, 0);
    let traffic = fleet.traffic.unwrap();
    assert_eq!(traffic.peak_egress_bps, 100);
    assert_eq!(traffic.admission_refusals, 2);
}

#[test]
fn damaged_node_period_cannot_block_other_summaries_or_truncate_wide_totals() {
    let mut store = Memory::default();
    let mut history = History::default();
    for node in [1, 2] {
        history.record(
            MIDNIGHT,
            Outcome::RelayStatus(relay(node, MIDNIGHT, 1, Some(u64::MAX))),
        );
    }
    commit(&mut history, &mut store, MIDNIGHT);
    let node_key = URL_SAFE_NO_PAD.encode([1; 32]);
    let (_, row) = store
        .records
        .iter_mut()
        .find(|(id, _)| id.ends_with(&node_key))
        .unwrap();
    *row = "corrupt".into();
    let now = MIDNIGHT + 60;
    history.record(now, Outcome::RelayStatus(relay(1, now, 1, Some(10))));
    commit(&mut history, &mut store, now);
    let mut rows = history.report(&store, now, Range::Days, None).unwrap();
    let fleet = rows.pop().unwrap().relay.unwrap();
    assert_eq!(
        fleet.traffic.unwrap().egress_bytes,
        (u128::from(u64::MAX) * 2 + 10).to_string()
    );
}

#[test]
fn daily_registrations_match_open_and_committed_minutes_across_utc_midnight() {
    let mut history = History::default();
    let mut store = Memory::default();
    history.record(MIDNIGHT - 1, Outcome::AccountCreated);
    assert_eq!(
        history.accounts_created_today(&store, MIDNIGHT).unwrap(),
        None
    );
    history.record(MIDNIGHT, Outcome::Response(Service::Registration, 200));
    assert_eq!(
        history.accounts_created_today(&store, MIDNIGHT).unwrap(),
        Some(0)
    );
    history.record(MIDNIGHT, Outcome::AccountCreated);
    commit(&mut history, &mut store, MIDNIGHT);
    let now = MIDNIGHT + MINUTE;
    history.record(now, Outcome::AccountCreated);
    assert_eq!(
        history.accounts_created_today(&store, now).unwrap(),
        Some(2)
    );
    commit(&mut history, &mut store, now);
    assert_eq!(
        history.accounts_created_today(&store, now).unwrap(),
        Some(2)
    );
}

#[test]
fn api_only_batch_survives_rollback_and_expires_without_heartbeats() {
    let mut history = History::default();
    let mut store = Memory::default();
    let start = history.record(MIDNIGHT, Outcome::AccountCreated).unwrap();
    for outcome in [
        Outcome::Response(Service::Devices, 200),
        Outcome::Response(Service::Login, 429),
        Outcome::Response(Service::Accounts, 503),
        Outcome::HandlerError(Service::Tickets),
    ] {
        assert_eq!(history.record(MIDNIGHT, outcome), None);
    }
    assert_eq!(store.put_count, 0);
    history.persist(&mut store.clone(), start).unwrap();
    commit(&mut history, &mut store, start);
    assert_eq!(store.put_count, 2);
    let mut rows = History::default()
        .report(&store, MIDNIGHT, Range::Hours, None)
        .unwrap();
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
    history.record(later, Outcome::Response(Service::Devices, 200));
    commit(&mut history, &mut store, later);
    assert_eq!(store.records.len(), 2);
}

#[test]
fn service_counts_match_the_live_window_across_committed_and_open_minutes() {
    let mut live = Activity::new(MIDNIGHT);
    let mut history = History::default();
    let mut store = Memory::default();
    let now = MIDNIGHT + MINUTE;
    for (at, outcomes) in [
        (
            MIDNIGHT,
            [
                Outcome::AccountCreated,
                Outcome::Response(Service::Login, 429),
                Outcome::Response(Service::Tickets, 503),
                Outcome::Response(Service::Accounts, 403),
            ],
        ),
        (
            now,
            [
                Outcome::RelayStatus(relay(1, now, 0, None)),
                Outcome::Response(Service::Login, 428),
                Outcome::HandlerError(Service::Tickets),
                Outcome::Response(Service::Devices, 200),
            ],
        ),
    ] {
        for outcome in outcomes {
            live.record(at, outcome);
            history.record(at, outcome);
        }
        if at == MIDNIGHT {
            commit(&mut history, &mut store, at);
        }
    }
    let live = serde_json::to_value(live.report(now)).unwrap();
    for committed in [false, true] {
        if committed {
            commit(&mut history, &mut store, now);
        }
        for range in [Range::Hours, Range::Days] {
            let mut rows = history.report(&store, now, range, None).unwrap();
            let api = serde_json::to_value(rows.pop().unwrap().api.unwrap()).unwrap();
            assert!(api["unclassified"].is_null());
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
            let node = history.report(&store, now, range, Some(&[1; 32])).unwrap();
            assert!(node.iter().all(|row| row.api.is_none()));
        }
    }
    assert_eq!(store.put_count, 6);
}

#[test]
fn unclassified_requests_survive_a_mid_period_upgrade_without_being_reassigned() {
    let mut store = Memory::default();
    let mut history = History::default();
    let old = serde_json::json!({
        "api": { "requests": 17, "server_errors": 4, "rate_limited": 2, "accounts_created": 1 },
        "reporting_minutes": 0, "complete_minutes": 0, "peak_active_sessions": 0,
        "peak_resident_shares": 0, "full_pool_samples": null, "traffic": null
    });
    for unit in ["h", "d"] {
        store.records.insert(
            format!("monitor/{unit}/{MIDNIGHT:020}/fleet"),
            old.to_string(),
        );
    }
    let mut rows = history
        .report(&store, MIDNIGHT, Range::Hours, None)
        .unwrap();
    let legacy = rows.pop().unwrap().api.unwrap();
    assert!(legacy.services.is_empty());
    assert_eq!(legacy.total.requests, 17);
    assert!(rows.pop().unwrap().api.is_none());

    let now = MIDNIGHT + MINUTE;
    history.record(now, Outcome::HandlerError(Service::Login));
    commit(&mut history, &mut store, now);
    for range in [Range::Hours, Range::Days] {
        let mut rows = History::default().report(&store, now, range, None).unwrap();
        let api = rows.pop().unwrap().api.unwrap();
        assert_eq!(api.total.requests, 18);
        assert_eq!(api.total.server_errors, 5);
        assert_eq!(api.accounts_created, 1);
        assert_eq!(api.services.len(), 1);
        assert_eq!(api.services[0].service, Service::Login);
        assert_eq!(api.services[0].counts.server_errors, 1);
        assert_eq!(api.services[0].counts.rate_limited, 0);
        let unclassified = api.unclassified.unwrap();
        assert_eq!(unclassified.requests, 17);
        assert_eq!(unclassified.server_errors, 4);
        assert_eq!(unclassified.rate_limited, 2);
    }
}
