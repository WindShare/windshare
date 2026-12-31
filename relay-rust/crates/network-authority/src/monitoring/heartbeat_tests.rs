use super::*;
use crate::fleet::NodeState;
use serde_json::{Value, json};

fn inspect(history: &History, store: &Memory, now: u64, hour: u64) -> (Value, Value) {
    let id = [1; 32];
    let rows = history.compare(store, now, Range::Hours, hour).unwrap();
    let node = json!(rows[&URL_SAFE_NO_PAD.encode(id)]);
    let report = |key| {
        let periods = history
            .report(store, now, Range::Hours, key)
            .unwrap()
            .periods;
        json!(periods.into_iter().find(|p| p.start == hour).unwrap())
    };
    assert_eq!(node, report(Some(&id)));
    (node, report(None))
}

#[test]
fn hibernation_between_consecutive_commits_preserves_the_silent_relay() {
    let mut auth = fixture();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut auth.store;
    for i in 0..10 {
        let mut history = collector();
        let start = MIDNIGHT + i * MINUTE;
        let at = start + 30;
        history.record(store, at, relay(2, at, 1, Some(0)).into());
        if i == 0 || i == 9 {
            history.record(store, at, relay(1, at, 1, Some(0)).into());
        }
        let writes = store.put_count;
        commit(&mut history, store, start);
        assert_eq!(store.put_count - writes, 3);
    }
    let (node, fleet) = inspect(&collector(), store, MIDNIGHT + 10 * MINUTE, MIDNIGHT);
    assert_eq!(node["coverage"]["timeout_seconds"], 360);
    assert_eq!(fleet["coverage"]["timed_out_nodes"], 1);
    assert_eq!(fleet["coverage"]["max_node_timeout_seconds"], 360);
    assert_eq!(fleet["observation"]["collected"], 10);
}

#[test]
fn full_minute_counts_do_not_prove_silence_when_the_checkpoint_is_missing() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut auth.store;
    let mut history = collector();
    history.record(store, MIDNIGHT, relay(1, MIDNIGHT, 1, None).into());
    commit(&mut history, store, MIDNIGHT);
    store
        .records
        .retain(|key, _| !key.starts_with("monitor/live/"));
    let mut cold = collector();
    cold.record(store, MIDNIGHT + MINUTE, Outcome::AccountCreated);
    commit(&mut cold, store, MIDNIGHT + MINUTE);
    let (node, fleet) = inspect(&collector(), store, MIDNIGHT + 2 * MINUTE, MIDNIGHT);
    assert_eq!(fleet["observation"]["collected"], 2);
    assert_eq!(fleet["observation"]["dropped_batches"], 0);
    assert_eq!(fleet["coverage"]["timed_out_nodes"], Value::Null);
    assert_eq!(node["coverage"]["timeout_seconds"], Value::Null);
}

#[test]
fn a_drain_preserves_clocks_and_a_disable_excludes_its_own_partial_minute() {
    for disable in [false, true] {
        let mut auth = fixture();
        let mut a = auth.seed_node([1; 32], Zone::Global, "relay");
        let mut b = auth.seed_node([2; 32], Zone::Global, "relay");
        let mut history = collector();
        let store = &mut auth.store;
        for i in 0..5 {
            let at = MIDNIGHT + i * MINUTE;
            history.record(store, at, relay(2, at, 1, Some(1)).into());
            if i == 0 || (i == 4 && !disable) {
                history.record(store, at, relay(1, at, 1, Some(1)).into());
            }
            if i == 2 {
                b.set_state(NodeState::Draining).unwrap();
                save(store, &key("node", &b.key), &b).unwrap();
                history.members_changed(store, at + 10);
            }
            if i == 3 && disable {
                a.set_state(NodeState::Disabled).unwrap();
                save(store, &key("node", &a.key), &a).unwrap();
                history.members_changed(store, at + 1);
            }
            commit(&mut history, store, at);
        }
        let (node, fleet) = inspect(&history, store, MIDNIGHT + 5 * MINUTE, MIDNIGHT);
        assert_eq!(
            node["coverage"]["timeout_seconds"],
            if disable { 0 } else { 60 }
        );
        assert_eq!(fleet["coverage"]["timed_out_nodes"], u64::from(!disable));
    }
}

#[test]
fn verified_silence_is_split_at_utc_boundaries_with_or_without_api_traffic() {
    for busy in [false, true] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let store = &mut auth.store;
        let mut history = collector();
        let first = MIDNIGHT - 6 * MINUTE;
        history.record(store, first, relay(1, first, 1, None).into());
        commit(&mut history, store, first);
        let recovery = MIDNIGHT + 3600;
        if busy {
            for at in ((first + MINUTE)..recovery).step_by(60) {
                history.record(store, at, Outcome::Response(Operation::Login, 200));
                commit(&mut history, store, at);
            }
        }
        history.record(store, recovery, relay(1, recovery, 1, None).into());
        let now = recovery + MINUTE;
        let writes = store.put_count;
        for committed in [false, true] {
            if committed {
                commit(&mut history, store, recovery);
                history = collector();
            }
            for (hour, seconds) in [(MIDNIGHT - 3600, 180), (MIDNIGHT, 3600), (recovery, 0)] {
                let (node, fleet) = inspect(&history, store, now, hour);
                assert_eq!(node["coverage"]["timeout_seconds"], seconds);
                assert_eq!(fleet["coverage"]["max_node_timeout_seconds"], seconds);
            }
            let days = history
                .report(store, now, Range::Days, Some(&[1; 32]))
                .unwrap()
                .periods;
            assert_eq!(json!(days[28])["coverage"]["timeout_seconds"], 180);
            assert_eq!(json!(days[29])["coverage"]["timeout_seconds"], 3600);
        }
        assert_eq!(store.put_count - writes, 3);
    }
}
