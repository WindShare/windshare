use super::*;
use crate::fleet::{NodeState, topology::Role};
use serde_json::json;

const HOUR: u64 = 60 * MINUTE;

#[test]
fn longest_timeout_can_span_two_shorter_period_edges() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - 12 * MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = collector(first);
    // Each local maximum lasts three minutes. The two-minute edges
    // touch across midnight, but uncollected minutes must break the run.
    for offset in (0..6).chain(7..14).chain(15..21) {
        let at = first + offset * MINUTE;
        if matches!(offset, 7 | 15) {
            history = collector(at);
        }
        history.record(at, Outcome::AccountCreated);
        commit(&mut history, store, at);
    }
    let now = first + 21 * MINUTE;
    let writes = store.put_count;
    for range in [Range::Hours, Range::Days] {
        let report = history.report(store, now, range, Some(&node.key)).unwrap();
        assert_eq!(
            json!(report)["longest_timeout"],
            json!({
                "start": MIDNIGHT - 2 * MINUTE, "end": MIDNIGHT + 2 * MINUTE,
            })
        );
        let current = report.periods.last().unwrap();
        assert_eq!(
            current.coverage.as_ref().unwrap().timeout_seconds,
            Some(5 * MINUTE)
        );
        assert_eq!(
            json!(current.coverage)["longest_timeout"],
            json!({
                "start": now - 3 * MINUTE, "end": now,
            })
        );
        let fleet = history.report(store, now, range, None).unwrap();
        assert!(json!(fleet).get("longest_timeout").is_none());
    }
    assert_eq!(store.put_count, writes);
}

#[test]
fn damaged_lifetimes_do_not_block_metrics_or_backdate_a_repaired_roster() {
    let mut authority = fixture();
    let relay_node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    store.put("monitor/roster", "damaged").unwrap();
    store
        .put(&key("monitor/closed/old", &relay_node.key), "damaged")
        .unwrap();
    let mut history = collector(MIDNIGHT);
    history.record(MIDNIGHT, Outcome::from(relay(1, MIDNIGHT, 1, Some(7))));
    commit(&mut history, store, MIDNIGHT);
    let next = MIDNIGHT + MINUTE;
    let earlier = history.today(store, next).unwrap();
    assert!(earlier.coverage.is_none());
    assert_eq!(earlier.relay.unwrap().traffic.unwrap().egress_bytes, "7");

    roster::reconcile(store, next).unwrap();
    history.invalidate_roster();
    history.record(next, Outcome::from(relay(1, next, 2, Some(0))));
    commit(&mut history, store, next);
    let recovered = collector(next + MINUTE)
        .today(store, next + MINUTE)
        .unwrap();
    let coverage = recovered.coverage.unwrap();
    assert_eq!(
        (
            coverage.heartbeat_minutes,
            coverage.sampled_minutes,
            coverage.collection.expected
        ),
        (1, 1, 1)
    );
    assert_eq!(recovered.relay.unwrap().traffic.unwrap().egress_bytes, "7");
}

#[test]
fn silent_unmeasurable_and_idle_relays_have_distinct_histories() {
    let mut authority = fixture();
    for id in 1..=3 {
        authority.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let now = MIDNIGHT + HOUR;
    let mut history = collector(MIDNIGHT);
    let before = store.put_count;
    for minute in 0..60 {
        let at = MIDNIGHT + minute * MINUTE;
        for (id, bytes) in [(1, Some(0)), (2, None)] {
            history.record(at, Outcome::from(relay(id, at, 0, bytes)));
        }
        commit(&mut history, store, at);
    }
    // Only two reporting nodes and the fleet, in two ranges. No per-gap writes.
    assert_eq!(store.put_count - before, 60 * 3 * 2);
    let history = collector(now);
    for range in [Range::Hours, Range::Days] {
        let nodes = history.compare(store, now, range, MIDNIGHT).unwrap();
        let node = |id| &nodes[&URL_SAFE_NO_PAD.encode([id; 32])];
        assert_eq!(nodes.len(), 3);
        for (id, heartbeats, sampled) in [(1, 60, 60), (2, 60, 0), (3, 0, 0)] {
            let coverage = node(id).coverage.as_ref().unwrap();
            assert_eq!(
                (
                    coverage.collection.expected,
                    coverage.heartbeat_minutes,
                    coverage.sampled_minutes
                ),
                (60, heartbeats, sampled)
            );
        }
        assert_eq!(json!(node(1))["relay"]["traffic"]["egress_bytes"], "0");
        assert!(node(2).relay.as_ref().unwrap().traffic.is_none());
        assert!(node(3).relay.is_none());
        assert_eq!(
            json!(node(3))["coverage"]["longest_timeout"],
            json!({"start": MIDNIGHT + crate::nodes::REPORT_STALE_SECONDS, "end": now})
        );
    }
    let today = history.today(store, now).unwrap();
    assert_eq!(
        json!(today.coverage),
        json!({
            "scope": "fleet", "timed_out_nodes": 1, "collection": {"expected": 60, "collected": 60, "lost": 0, "unknown": 0},
            "heartbeat_minutes": 0, "sampled_minutes": 0, "timeout_seconds": HOUR - crate::nodes::REPORT_STALE_SECONDS
        })
    );
}

#[test]
fn unobserved_silence_preserves_lifetimes_without_accusing_relays() {
    let mut authority = fixture();
    let mut relay = authority.seed_node([1; 32], Zone::Global, "relay");
    let mut stun = listed_node([2; 32], Zone::Global, "stun");
    stun.spec.roles = vec![Role::Stun];
    save(&mut authority.store, &key("node", &stun.key), &stun).unwrap();
    let store = &mut authority.store;
    let id = relay.spec.node_key.clone();
    let start = MIDNIGHT + 5 * MINUTE;
    roster::initialize(store, start - 1).unwrap();
    let writes = store.put_count;
    relay.set_state(NodeState::Draining).unwrap();
    save(store, &key("node", &relay.key), &relay).unwrap();
    roster::reconcile(store, start + MINUTE).unwrap();
    assert_eq!(store.put_count, writes + 1);
    relay.set_state(NodeState::Disabled).unwrap();
    save(store, &key("node", &relay.key), &relay).unwrap();
    roster::reconcile(store, start + 3 * MINUTE + 50).unwrap();
    store.delete(&key("node", &relay.key)).unwrap();
    roster::reconcile(store, start + 4 * MINUTE).unwrap();
    let now = MIDNIGHT + 2 * HOUR;
    let history = collector(now);
    let earlier = history
        .compare(store, now, Range::Hours, MIDNIGHT - HOUR)
        .unwrap();
    assert!(earlier.is_empty());
    let hour = history.compare(store, now, Range::Hours, MIDNIGHT).unwrap();
    assert_eq!(hour.len(), 1);
    assert_eq!(
        json!(hour[&id].coverage),
        json!({
            "scope": "node", "alias": relay.spec.alias, "heartbeat_minutes": 0,
            "collection": {"expected": 3, "collected": 0, "lost": 0, "unknown": 3},
            "sampled_minutes": 0, "longest_timeout": null, "timeout_seconds": null
        })
    );
    assert!(
        history
            .compare(store, now, Range::Hours, MIDNIGHT + HOUR)
            .unwrap()
            .is_empty()
    );
    let fleet = history.today(store, now).unwrap();
    assert!(fleet.api.is_none() && fleet.relay.is_none());
    assert_eq!(json!(fleet.coverage)["timed_out_nodes"], 0);
    let later = MIDNIGHT + 31 * DAY_SECONDS;
    let mut history = collector(later);
    history.record(later, Outcome::AccountCreated);
    commit(&mut history, store, later);
    assert_eq!(store.scan("monitor/closed/", None).unwrap().len(), 0);
}

#[test]
fn delayed_flush_does_not_bridge_reactivation_or_count_exact_deadlines() {
    let mut authority = fixture();
    let a = authority.seed_node([1; 32], Zone::Global, "relay");
    let b = authority.seed_node([2; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = collector(MIDNIGHT);
    for offset in [0, 2, 5] {
        let at = MIDNIGHT + offset * MINUTE;
        history.record(at, Outcome::from(relay(1, at, 0, Some(0))));
    }
    for offset in [1, 3, 4] {
        history.record(
            MIDNIGHT + offset * MINUTE,
            Outcome::Response(Operation::RefreshTicket, 200),
        );
    }
    // A report for a different key cannot make up for B in the previous minute.
    history.record(MIDNIGHT, Outcome::from(relay(3, MIDNIGHT, 0, Some(0))));
    store.delete(&key("node", &b.key)).unwrap();
    roster::reconcile(store, MIDNIGHT + 2 * MINUTE).unwrap();
    save(store, &key("node", &b.key), &b).unwrap();
    roster::reconcile(store, MIDNIGHT + 4 * MINUTE).unwrap();
    history.invalidate_roster();
    let now = MIDNIGHT + 6 * MINUTE;
    let pending = json!(history.today(store, now).unwrap());
    for offset in [5, 0, 2] {
        commit(&mut history, store, MIDNIGHT + offset * MINUTE);
    }
    let history = collector(now);
    let today = history.today(store, now).unwrap();
    assert_eq!(pending, json!(today));
    assert_eq!(
        json!(today.coverage),
        json!({
            "scope": "fleet", "timed_out_nodes": 0, "timeout_seconds": 0,
            "collection": {"expected": 6, "collected": 6, "lost": 0, "unknown": 0},
            "heartbeat_minutes": 1, "sampled_minutes": 1
        })
    );
    let nodes = history.compare(store, now, Range::Days, MIDNIGHT).unwrap();
    let gaps = json!(nodes[&b.spec.node_key].coverage);
    assert_eq!(gaps["collection"]["expected"], 4);
    assert!(gaps["longest_timeout"].is_null());
    let active = json!(nodes[&a.spec.node_key].coverage);
    assert_eq!(active["heartbeat_minutes"], 3);
    assert!(active["longest_timeout"].is_null());
    let detail = history
        .report(store, now, Range::Days, Some(&b.key))
        .unwrap();
    assert_eq!(json!(detail.longest_timeout), gaps["longest_timeout"]);
    assert_eq!(
        json!(detail.periods.last().unwrap()),
        json!(nodes[&b.spec.node_key])
    );
}
