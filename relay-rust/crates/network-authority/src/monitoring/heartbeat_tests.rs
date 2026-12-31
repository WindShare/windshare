use super::*;
use crate::fleet::NodeState;
use serde_json::{Value, json};

fn report_status(auth: &mut Authority<Memory, Clock>, history: &mut History, at: u64) {
    let heartbeat = NodeHeartbeat {
        created_at: at,
        reported_at: at,
        build: None,
        load: Load {
            relay_budget: None,
            applied_policy_version: 1,
            resident_shares: 0,
            active_sessions: 0,
            wire_bytes: 0,
            forwarded_bytes: 0,
            admission_refusals: 0,
            connections: None,
        },
    };
    let receipt = auth
        .record_heartbeat([1; 32], Some(1), None, heartbeat)
        .unwrap()
        .unwrap();
    history.record(&auth.store, at, Outcome::RelayStatus(receipt));
}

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
fn restart_during_an_open_minute_uses_the_status_that_survived_eviction() {
    for (recovery, expected) in [(220, 0), (300, 58)] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let mut history = collector();
        report_status(&mut auth, &mut history, MIDNIGHT);
        commit(&mut history, &mut auth.store, MIDNIGHT);
        report_status(&mut auth, &mut history, MIDNIGHT + 62);
        let mut cold = collector();
        auth.store.reset_reads();
        let writes = auth.store.put_count;
        for offset in (MINUTE..recovery / MINUTE * MINUTE).step_by(60) {
            cold.record(
                &auth.store,
                MIDNIGHT + offset + 10,
                Outcome::Response(Operation::Login, 200),
            );
            if offset == MINUTE {
                assert_eq!(auth.store.key_reads(&key("node-load", &[1; 32])), 0);
            }
            commit(&mut cold, &mut auth.store, MIDNIGHT + offset);
        }
        let last = MIDNIGHT + recovery / MINUTE * MINUTE;
        report_status(&mut auth, &mut cold, MIDNIGHT + recovery);
        let now = last + MINUTE;
        let preview = inspect(&cold, &auth.store, now, MIDNIGHT);
        commit(&mut cold, &mut auth.store, last);
        assert_eq!(preview, inspect(&collector(), &auth.store, now, MIDNIGHT));
        assert_eq!(preview.0["coverage"]["timeout_seconds"], expected);
        assert_eq!(
            preview.1["coverage"]["timed_out_nodes"],
            u64::from(expected > 0)
        );
        assert_eq!(
            auth.store.put_count - writes,
            1 + 3 * usize::try_from(recovery / MINUTE).unwrap()
        );
    }
}

#[test]
fn first_status_after_restart_keeps_the_receipt_it_replaced() {
    for (lost, expected) in [(true, 0), (false, 30)] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let mut history = collector();
        report_status(&mut auth, &mut history, MIDNIGHT + 10);
        for offset in [60, 120] {
            history.record(&auth.store, MIDNIGHT + offset, Outcome::AccountCreated);
        }
        commit(&mut history, &mut auth.store, MIDNIGHT + 120);
        if lost {
            report_status(&mut auth, &mut history, MIDNIGHT + 182);
        }
        let mut cold = collector();
        auth.store.reset_reads();
        report_status(&mut auth, &mut cold, MIDNIGHT + 220);
        commit(&mut cold, &mut auth.store, MIDNIGHT + 180);
        assert_eq!(auth.store.key_reads(&key("node-load", &[1; 32])), 1);
        let (node, _) = inspect(&collector(), &auth.store, MIDNIGHT + 240, MIDNIGHT);
        assert_eq!(node["coverage"]["timeout_seconds"], expected);
    }
}

#[test]
fn delayed_flush_recovers_from_the_first_pending_status_across_minutes() {
    let mut auth = fixture();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    let mut history = collector();
    report_status(&mut auth, &mut history, MIDNIGHT);
    commit(&mut history, &mut auth.store, MIDNIGHT);
    report_status(&mut auth, &mut history, MIDNIGHT + 62);

    let mut cold = collector();
    for offset in [70, 130, 190, 250] {
        let at = MIDNIGHT + offset;
        cold.record(&auth.store, at, relay(2, at, 1, None).into());
    }
    report_status(&mut auth, &mut cold, MIDNIGHT + 300);
    report_status(&mut auth, &mut cold, MIDNIGHT + 310);
    auth.store.reset_reads();
    // A retry of minute one can run after the status row has advanced twice.
    let now = MIDNIGHT + 360;
    let preview = inspect(&cold, &auth.store, now, MIDNIGHT);
    commit(&mut cold, &mut auth.store, MIDNIGHT + MINUTE);
    commit(&mut cold, &mut auth.store, MIDNIGHT + 300);
    assert_eq!(preview, inspect(&collector(), &auth.store, now, MIDNIGHT));
    assert_eq!(preview.0["coverage"]["timeout_seconds"], 58);
    assert_eq!(auth.store.key_reads(&key("node-load", &[1; 32])), 0);
}

#[test]
fn an_uncertain_gap_does_not_hide_verified_silence_after_the_last_status() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let mut history = collector();
    report_status(&mut auth, &mut history, MIDNIGHT);
    for offset in [60, 120] {
        history.record(&auth.store, MIDNIGHT + offset, Outcome::AccountCreated);
    }
    commit(&mut history, &mut auth.store, MIDNIGHT + 120);
    report_status(&mut auth, &mut history, MIDNIGHT + 190);
    report_status(&mut auth, &mut history, MIDNIGHT + 210);
    let mut cold = collector();
    cold.record(&auth.store, MIDNIGHT + 230, Outcome::AccountCreated);
    commit(&mut cold, &mut auth.store, MIDNIGHT + 180);
    let (node, _) = inspect(&cold, &auth.store, MIDNIGHT + 240, MIDNIGHT);
    assert_eq!(node["coverage"]["timeout_seconds"], Value::Null);
    report_status(&mut auth, &mut cold, MIDNIGHT + 420);
    commit(&mut cold, &mut auth.store, MIDNIGHT + 420);
    let (node, _) = inspect(&collector(), &auth.store, MIDNIGHT + 480, MIDNIGHT);
    assert_eq!(node["coverage"]["timeout_seconds"], 30);
}

#[test]
fn unavailable_status_breaks_only_the_affected_clock() {
    for damaged in [false, true] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        auth.seed_node([2; 32], Zone::Global, "silent");
        let mut history = collector();
        report_status(&mut auth, &mut history, MIDNIGHT);
        commit(&mut history, &mut auth.store, MIDNIGHT);
        let store = &mut auth.store;
        let record = key("node-load", &[1; 32]);
        if damaged {
            store.put(&record, "corrupt").unwrap();
        } else {
            store.delete(&record).unwrap();
        }
        let mut cold = collector();
        for offset in [60, 120, 180] {
            cold.record(store, MIDNIGHT + offset, Outcome::AccountCreated);
            commit(&mut cold, store, MIDNIGHT + offset);
        }
        let (node, fleet) = inspect(&collector(), store, MIDNIGHT + 240, MIDNIGHT);
        assert_eq!(node["coverage"]["timeout_seconds"], Value::Null);
        assert_eq!(fleet["coverage"]["timed_out_nodes"], 1);
        assert_eq!(fleet["coverage"]["max_node_timeout_seconds"], 60);
    }
}

#[test]
fn hibernation_between_consecutive_commits_preserves_the_silent_relay() {
    let mut auth = fixture();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    for i in 0..10 {
        let mut history = collector();
        let start = MIDNIGHT + i * MINUTE;
        let at = start + 30;
        history.record(&auth.store, at, relay(2, at, 1, Some(0)).into());
        if i == 0 || i == 9 {
            report_status(&mut auth, &mut history, at);
        }
        let store = &mut auth.store;
        let writes = store.put_count;
        commit(&mut history, store, start);
        assert_eq!(store.put_count - writes, 3);
    }
    let (node, fleet) = inspect(&collector(), &auth.store, MIDNIGHT + 10 * MINUTE, MIDNIGHT);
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
    let report = collector()
        .report(store, MIDNIGHT + 2 * MINUTE, Range::Hours, None)
        .unwrap();
    assert!(report.reported_batch_drops.is_none());
    assert_eq!(fleet["coverage"]["timed_out_nodes"], Value::Null);
    assert_eq!(node["coverage"]["timeout_seconds"], Value::Null);
}

#[test]
fn a_missing_checkpoint_keeps_fresh_receipts_but_cannot_certify_an_old_one() {
    for (delay, lose_checkpoint, seconds, affected) in [
        (110, true, json!(0), json!(0)),
        (230, false, json!(50), json!(1)),
        (230, true, Value::Null, Value::Null),
    ] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let mut history = collector();
        report_status(&mut auth, &mut history, MIDNIGHT);
        let start = MIDNIGHT + delay / MINUTE * MINUTE;
        for at in ((MIDNIGHT + MINUTE)..start).step_by(60) {
            history.record(&auth.store, at, Outcome::AccountCreated);
        }
        commit(&mut history, &mut auth.store, start - MINUTE);
        if lose_checkpoint {
            auth.store
                .records
                .retain(|key, _| !key.starts_with("monitor/live/"));
        }
        let mut cold = collector();
        report_status(&mut auth, &mut cold, MIDNIGHT + delay);
        let now = start + MINUTE;
        let preview = inspect(&cold, &auth.store, now, MIDNIGHT);
        let writes = auth.store.put_count;
        commit(&mut cold, &mut auth.store, start);
        assert_eq!(auth.store.put_count - writes, 3);
        assert_eq!(preview, inspect(&collector(), &auth.store, now, MIDNIGHT));
        assert_eq!(preview.0["coverage"]["timeout_seconds"], seconds);
        assert_eq!(preview.1["coverage"]["max_node_timeout_seconds"], seconds);
        assert_eq!(preview.1["coverage"]["timed_out_nodes"], affected);
    }
}

#[test]
fn a_cold_clock_cannot_certify_the_prefix_of_a_new_utc_day() {
    for (before_midnight, recovery, watch_before_midnight, expected) in [
        (300, 50, false, Value::Null),
        (300, 50, true, Value::Null),
        (300, 0, false, json!(0)),
        (130, 50, false, json!(0)),
        (131, 50, false, Value::Null),
    ] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let mut history = collector();
        let first = MIDNIGHT - before_midnight;
        report_status(&mut auth, &mut history, first);
        commit(&mut history, &mut auth.store, first / MINUTE * MINUTE);
        if watch_before_midnight {
            let mut watching = collector();
            watching.record(&auth.store, MIDNIGHT - 10, Outcome::AccountCreated);
            commit(&mut watching, &mut auth.store, MIDNIGHT - MINUTE);
        }
        let mut cold = collector();
        report_status(&mut auth, &mut cold, MIDNIGHT + recovery);
        commit(&mut cold, &mut auth.store, MIDNIGHT);
        let now = MIDNIGHT + MINUTE;
        let (node, fleet) = inspect(&collector(), &auth.store, now, MIDNIGHT);
        assert_eq!(node["coverage"]["timeout_seconds"], expected);
        assert_eq!(fleet["coverage"]["timed_out_nodes"], expected);
        let day = collector().today(&auth.store, now).unwrap();
        assert_eq!(json!(day)["coverage"]["timed_out_nodes"], expected);
    }
}

#[test]
fn a_lost_receipt_after_a_watch_only_proves_freshness_from_its_arrival() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let mut history = collector();
    history.record(&auth.store, MIDNIGHT - 10, Outcome::AccountCreated);
    commit(&mut history, &mut auth.store, MIDNIGHT - MINUTE);
    // Only the status survives eviction. Its arrival says nothing about
    // the first 20 seconds of the day.
    report_status(&mut auth, &mut history, MIDNIGHT + 20);
    let mut cold = collector();
    report_status(&mut auth, &mut cold, MIDNIGHT + 50);
    commit(&mut cold, &mut auth.store, MIDNIGHT);
    let (node, _) = inspect(&cold, &auth.store, MIDNIGHT + MINUTE, MIDNIGHT);
    assert_eq!(node["coverage"]["timeout_seconds"], Value::Null);

    report_status(&mut auth, &mut cold, MIDNIGHT + 250);
    commit(&mut cold, &mut auth.store, MIDNIGHT + 240);
    let (node, _) = inspect(&collector(), &auth.store, MIDNIGHT + 300, MIDNIGHT);
    assert_eq!(node["coverage"]["timeout_seconds"], 20);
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
