use super::*;
use crate::RelayReceipt;
use serde_json::json;

#[test]
fn jitter_changes_coverage_but_never_creates_a_timeout() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = History::new(MIDNIGHT);
    for offset in [59, 120, 179, 240, 299] {
        let at = MIDNIGHT + offset;
        history.record(at, Outcome::from(relay(1, at, 0, Some(1))));
    }
    for offset in [1, 3] {
        history.record(
            MIDNIGHT + offset * MINUTE,
            Outcome::HandlerError(Service::Login),
        );
    }
    let now = MIDNIGHT + 5 * MINUTE;
    commit(&mut history, store, now - MINUTE);
    let fleet = history.today(store, now).unwrap();
    assert_eq!(fleet.api.unwrap().total.server_errors, 2);
    let coverage = fleet.coverage.unwrap();
    assert_eq!(
        (coverage.heartbeat_minutes, coverage.collection.collected),
        (3, 5)
    );
    assert_eq!(coverage.timeout_seconds, Some(0));
    let report = history
        .report(store, now, Range::Hours, Some(&node.key))
        .unwrap();
    assert!(report.longest_timeout.is_none());
    assert_eq!(
        report
            .periods
            .last()
            .unwrap()
            .coverage
            .as_ref()
            .unwrap()
            .timeout_seconds,
        Some(0)
    );
}

#[test]
fn fleet_unions_overlapping_seconds_and_uses_both_edges_of_receipt_minutes() {
    let mut authority = fixture();
    for id in 1..=4 {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut authority.store;
    let first = MIDNIGHT - 3 * MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = History::new(first);
    for at in [first, first + MINUTE, first + 2 * MINUTE, MIDNIGHT] {
        history.record(at, Outcome::AccountCreated);
    }
    for (id, last, recovery) in [(1, 5, 20), (2, 12, 34), (3, 48, 51), (4, 50, 51)] {
        for at in [first, first + last, MIDNIGHT + recovery, MIDNIGHT + 59] {
            history.record(at, Outcome::from(relay(id, at, 0, None)));
        }
    }
    let now = MIDNIGHT + MINUTE;
    assert_eq!(
        history
            .today(store, now - 1)
            .unwrap()
            .coverage
            .unwrap()
            .timeout_seconds,
        None
    );
    let before = json!(history.today(store, now).unwrap());
    let through = now - MINUTE;
    history.persist(&mut store.clone(), through).unwrap();
    commit(&mut history, store, through);
    let history = History::new(now);
    assert_eq!(before, json!(history.today(store, now).unwrap()));
    assert_eq!(before["coverage"]["timeout_seconds"], 32);
    assert_eq!(before["coverage"]["timed_out_nodes"], 4);
    for range in [Range::Hours, Range::Days] {
        let rows = history.compare(store, now, range, MIDNIGHT).unwrap();
        for (id, seconds) in [(1, 15), (2, 22), (3, 3), (4, 1)] {
            let row = &rows[&URL_SAFE_NO_PAD.encode([id; 32])];
            let coverage = row.coverage.as_ref().unwrap();
            assert_eq!(coverage.heartbeat_minutes, 1);
            assert_eq!(coverage.timeout_seconds, Some(seconds));
        }
    }
}

#[test]
fn a_dropped_batch_or_collector_restart_breaks_an_active_timeout() {
    for restart in [true, false] {
        let mut authority = fixture();
        let node = authority.seed_node([1; 32], Zone::Global, "relay");
        let store = &mut authority.store;
        roster::initialize(store, MIDNIGHT).unwrap();
        let mut history = History::new(MIDNIGHT);
        for offset in 0..4 {
            let at = MIDNIGHT + offset * MINUTE;
            history.record(at, Outcome::AccountCreated);
            commit(&mut history, store, at);
        }
        let boundary = MIDNIGHT + 4 * MINUTE;
        if restart {
            history = History::new(boundary + 1);
        } else {
            // The next six minutes evict this batch without a commit.
            history.record(boundary, Outcome::AccountCreated);
        }
        for offset in 1..=6 {
            history.record(boundary + offset * MINUTE, Outcome::AccountCreated);
        }
        let now = boundary + 7 * MINUTE;
        let before = json!(history.today(store, now).unwrap());
        commit(&mut history, store, now - MINUTE);
        assert_eq!(before, json!(history.today(store, now).unwrap()));
        let coverage = &before["coverage"];
        assert_eq!(coverage["timeout_seconds"], 4 * MINUTE);
        assert_eq!(coverage["collection"]["lost"], u64::from(!restart));
        assert_eq!(coverage["collection"]["unknown"], u64::from(restart));
        let report = history
            .report(store, now, Range::Days, Some(&node.key))
            .unwrap();
        let longest = report.longest_timeout.unwrap();
        assert_eq!((longest.start, longest.end), (now - 3 * MINUTE, now));
    }
}

#[test]
fn liveness_alone_ends_silence_without_inventing_load_or_replaying_counters() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = History::new(MIDNIGHT);
    for minute in 0..6 {
        let at = MIDNIGHT + MINUTE * minute;
        history.record(at, Outcome::Response(Service::Login, 200));
        if minute == 3 {
            history.record(
                at + 7,
                Outcome::RelayStatus(RelayReceipt::Liveness {
                    node: node.key,
                    reported_at: at + 7,
                }),
            );
        }
        commit(&mut history, store, at);
    }
    let now = MIDNIGHT + 6 * MINUTE;
    let fleet = history.today(store, now).unwrap();
    assert!(fleet.relay.is_none());
    let rows = history.compare(store, now, Range::Days, MIDNIGHT).unwrap();
    let row = &rows[&node.spec.node_key];
    assert!(row.relay.is_none());
    for coverage in [row.coverage.as_ref().unwrap(), &fleet.coverage.unwrap()] {
        assert_eq!(coverage.timeout_seconds, Some(7));
        assert_eq!(
            (coverage.heartbeat_minutes, coverage.sampled_minutes),
            (1, 0)
        );
    }
}
