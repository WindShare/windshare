use super::*;
use serde_json::{Value, json};

#[test]
fn wrapped_live_scan_orders_evidence_and_isolates_corrupt_and_expired_slots() {
    let mut store = Memory::default();
    let mut history = collector();
    let login = Operation::Login;
    for (offset, outcome) in [
        (2, Outcome::AccountCreated),
        (13, Outcome::HandlerError(login)),
        (15, Outcome::Response(login, 200)),
    ] {
        let at = MIDNIGHT + offset * MINUTE;
        history.record(&store, at, outcome);
        commit(&mut history, &mut store, at);
    }
    store.records.insert("monitor/live/14".into(), "bad".into());
    let now = MIDNIGHT + 17 * MINUTE;
    history.record(&store, now, Outcome::Response(login, 200));
    store.reset_reads();
    let report = json!(history.activity(&store, now));
    assert_window_read(&store, "monitor/live/", 15);
    assert_eq!(report["last_errors"][0]["subsequent_successes"], 2);
    assert_eq!(report["accounts_created"], 0);
    assert!(report["minutes"][11].is_null());
    assert_eq!(report["minutes"][14]["first_second"], now);
    assert_eq!(report["total"]["requests"], 3);
}

#[test]
fn live_slots_survive_restart_preserve_errors_and_expire_by_utc_minute() {
    let mut history = collector();
    let mut store = Memory::default();
    let failed = Outcome::Response(Operation::SendRegistrationEmail, 503);
    for (offset, result) in [
        (0, failed),
        (20, Outcome::Response(Operation::Register, 200)),
        (33, failed),
    ] {
        history.record(&store, MIDNIGHT + offset, result);
    }
    history.record(
        &store,
        MIDNIGHT + 1,
        relay(1, MIDNIGHT + 1, 2, Some(30)).into(),
    );
    let preview = json!(history.activity(&store, MIDNIGHT + 59));
    commit(&mut history, &mut store, MIDNIGHT);
    let mut cold = collector();
    let restored = json!(cold.activity(&store, MIDNIGHT + 59));
    assert_eq!(preview, restored);
    assert_eq!(restored["minutes"][14]["relay"]["active_sessions"], 2);
    assert_eq!(
        restored["last_errors"],
        json!([{"at":MIDNIGHT+33,"operation":"registration_send_email","service":"registration","count":2, "subsequent_successes":0}])
    );
    let next = MIDNIGHT + 2 * MINUTE;
    cold.record(&store, next, failed);
    let current = json!(cold.activity(&store, next));
    assert!(current["minutes"][13].is_null());
    assert_eq!(current["last_errors"][0]["count"], 3);
    let now = MIDNIGHT + 15 * MINUTE;
    assert!(
        json!(collector().activity(&store, now))["minutes"]
            .as_array()
            .unwrap()
            .iter()
            .all(serde_json::Value::is_null)
    );
    cold.record(&store, now, Outcome::AccountCreated);
    commit(&mut cold, &mut store, now);
    assert_eq!(
        store
            .records
            .keys()
            .filter(|k| k.starts_with("monitor/live/"))
            .count(),
        2
    );
    let latest = json!(collector().activity(&store, now));
    assert_eq!(latest["total"]["requests"], 2);
    assert_eq!(latest["accounts_created"], 1);
}

#[test]
fn jitter_does_not_create_timeouts_and_silent_nodes_stay_inspectable() {
    let mut auth = fixture();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    let store = &mut auth.store;
    let mut history = collector();
    for offset in [59, 120, 179, 240, 299] {
        let at = MIDNIGHT + offset;
        history.record(store, at, relay(1, at, 0, Some(0)).into());
    }
    for i in [1, 3] {
        history.record(store, MIDNIGHT + i * MINUTE, Outcome::AccountCreated);
    }
    let end = MIDNIGHT + 5 * MINUTE;
    let view = |history: &History, store: &Memory| {
        json!(history.compare(store, end, Range::Hours, MIDNIGHT).unwrap())
    };
    let preview = view(&history, store);
    commit(&mut history, store, end - MINUTE);
    let rows = view(&collector(), store);
    assert_eq!(preview, rows);
    let active = &rows[URL_SAFE_NO_PAD.encode([1; 32])]["coverage"];
    assert_eq!(active["heartbeat_minutes"], 3);
    assert_eq!(active["timeout_seconds"], 0);
    let silent = &rows[URL_SAFE_NO_PAD.encode([2; 32])];
    assert_eq!(silent["coverage"]["timeout_seconds"], 61);
    assert!(silent["relay"].is_null());
    assert_eq!(
        json!(history.today(store, end).unwrap())["coverage"]["timed_out_nodes"],
        1
    );
}

#[test]
fn silence_is_not_filled_and_recycled_slots_cannot_prove_an_outage() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut auth.store;
    let mut history = collector();
    history.record(store, MIDNIGHT, relay(1, MIDNIGHT, 1, None).into());
    commit(&mut history, store, MIDNIGHT);
    let writes = store.put_count;
    let later = MIDNIGHT + 16 * MINUTE;
    assert!(history.persist(store, later - MINUTE).unwrap().is_none());
    assert_eq!(store.put_count, writes);
    let mut history = collector();
    history.record(store, later, Outcome::AccountCreated);
    commit(&mut history, store, later);
    let day = json!(history.today(store, later + MINUTE).unwrap());
    assert_eq!(day["observation"], json!({"expected":17,"collected":2}));
    assert_eq!(day["coverage"]["timed_out_nodes"], Value::Null);
    let rows = json!(
        history
            .compare(store, later + MINUTE, Range::Hours, MIDNIGHT)
            .unwrap()
    );
    assert_eq!(
        rows[URL_SAFE_NO_PAD.encode([1; 32])]["coverage"]["timeout_seconds"],
        Value::Null
    );
}

#[test]
fn operation_evidence_is_ordered_per_route_across_live_slots_and_restart() {
    let mut store = Memory::default();
    let mut history = collector();
    let failed = Outcome::HandlerError(Operation::SendRegistrationEmail);
    let success = Outcome::Response(Operation::SendRegistrationEmail, 204);
    for (offset, outcome) in [
        (1, success),
        (2, failed),
        (2, success),
        (3, Outcome::AccountCreated),
        (4, Outcome::Response(Operation::SendRegistrationEmail, 429)),
        (5, success),
    ] {
        history.record(&store, MIDNIGHT + offset, outcome);
    }
    let errors = |history: &History, store: &Memory, at| {
        json!(history.activity(store, MIDNIGHT + at))["last_errors"].clone()
    };
    assert_eq!(errors(&history, &store, 5)[0]["subsequent_successes"], 1);
    commit(&mut history, &mut store, MIDNIGHT);
    let mut history = collector();
    history.record(&store, MIDNIGHT + MINUTE, success);
    assert_eq!(
        errors(&history, &store, MINUTE)[0]["subsequent_successes"],
        2
    );
    commit(&mut history, &mut store, MIDNIGHT + MINUTE);
    assert_eq!(
        errors(&collector(), &store, MINUTE * 2)[0]["subsequent_successes"],
        2
    );
    history.record(&store, MIDNIGHT + 2 * MINUTE, failed);
    let totals = errors(&history, &store, MINUTE * 2);
    assert_eq!(totals[0]["count"], 2);
    assert_eq!(totals[0]["subsequent_successes"], 0);
    assert_eq!(errors(&history, &store, 17 * MINUTE), json!([]));
}

#[test]
fn silence_does_not_depend_on_logins_or_idle_writes() {
    for busy in [false, true] {
        let mut auth = fixture();
        auth.seed_node([1; 32], Zone::Global, "relay");
        let store = &mut auth.store;
        let mut history = collector();
        let first = MIDNIGHT + 5;
        history.record(store, first, relay(1, first, 1, None).into());
        commit(&mut history, store, MIDNIGHT);
        let writes = store.put_count;
        if busy {
            for index in 1..10 {
                let at = MIDNIGHT + index * MINUTE;
                history.record(store, at, Outcome::Response(Operation::Login, 200));
                commit(&mut history, store, at);
            }
        }
        let at = first + 10 * MINUTE;
        history.record(store, at, relay(1, at, 0, None).into());
        let now = MIDNIGHT + 11 * MINUTE;
        let preview = json!(history.today(store, now).unwrap());
        // A successful callback in a transaction that rolls back must not
        // advance the collector or consume the overdue interval.
        history.persist(&mut store.clone(), now - MINUTE).unwrap();
        assert_eq!(preview, json!(history.today(store, now).unwrap()));
        commit(&mut history, store, now - MINUTE);
        assert_eq!(store.put_count - writes, if busy { 30 } else { 3 });
        assert_eq!(preview, json!(collector().today(store, now).unwrap()));
        assert_eq!(preview["coverage"]["timed_out_nodes"], 1);
        for range in [Range::Hours, Range::Days] {
            let rows = json!(collector().compare(store, now, range, MIDNIGHT).unwrap());
            assert_eq!(
                rows[URL_SAFE_NO_PAD.encode([1; 32])]["coverage"]["timeout_seconds"],
                420
            );
        }
    }
}

#[test]
fn overdue_seconds_never_spill_into_the_wrong_utc_period() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut auth.store;
    let mut history = collector();
    let first = MIDNIGHT - 6 * MINUTE;
    let recovery = MIDNIGHT + 2 * MINUTE;
    for at in [first, recovery] {
        history.record(store, at, relay(1, at, 0, None).into());
        commit(&mut history, store, at);
    }
    let id = URL_SAFE_NO_PAD.encode([1; 32]);
    for (range, width) in [(Range::Hours, 3600), (Range::Days, DAY_SECONDS)] {
        let read = |start| {
            let rows = json!(
                history
                    .compare(store, recovery + MINUTE, range, start)
                    .unwrap()
            );
            rows[&id]["coverage"]["timeout_seconds"].clone()
        };
        assert_eq!(read(MIDNIGHT - width), 180);
        assert_eq!(read(MIDNIGHT), 120);
    }
}

#[test]
fn losing_an_uncommitted_heartbeat_breaks_the_silence_clock() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut auth.store;
    let mut history = collector();
    history.record(store, MIDNIGHT, relay(1, MIDNIGHT, 0, None).into());
    commit(&mut history, store, MIDNIGHT);
    let lost = MIDNIGHT + 10 * MINUTE;
    history.record(store, lost, relay(1, lost, 0, None).into());
    for i in 1..=6 {
        history.record(store, lost + i * MINUTE, Outcome::AccountCreated);
    }
    commit(&mut history, store, lost + 6 * MINUTE);
    let rows = json!(
        history
            .compare(store, lost + 7 * MINUTE, Range::Hours, MIDNIGHT)
            .unwrap()
    );
    let row = &rows[URL_SAFE_NO_PAD.encode([1; 32])];
    assert_eq!(row["coverage"]["timeout_seconds"], 3 * MINUTE);
    assert_eq!(row["observation"], json!({"expected":17,"collected":7}));
    assert_eq!(row["coverage"]["heartbeat_minutes"], 1);
}

#[test]
fn cross_midnight_drops_are_reported_once_for_the_fleet_only() {
    let mut history = collector();
    let mut store = Memory::default();
    // Two evictions carry their count into the first surviving minute at midnight.
    let now = MIDNIGHT + 6 * MINUTE;
    let first = MIDNIGHT - 2 * MINUTE;
    for minute in first / MINUTE..now / MINUTE {
        history.record(&store, minute * MINUTE, Outcome::AccountCreated);
    }
    let check = |history: &History, store: &Memory| {
        let full = json!({"expected":6,"collected":6});
        assert_eq!(json!(history.today(store, now).unwrap().observation), full);
        for range in [Range::Hours, Range::Days] {
            let report = json!(history.report(store, now, range, None).unwrap());
            assert_eq!(report["reported_batch_drops"], 2);
            let periods = report["periods"].as_array().unwrap();
            assert_eq!(periods.last().unwrap()["observation"], full);
            assert_eq!(periods[periods.len() - 2]["observation"]["collected"], 0);
            let node = json!(history.report(store, now, range, Some(&[1; 32])).unwrap());
            assert!(node.get("reported_batch_drops").is_none());
        }
    };
    check(&history, &store);
    commit(&mut history, &mut store, MIDNIGHT);
    check(&history, &store);
    commit(&mut history, &mut store, now - MINUTE);
    check(&collector(), &store);
}

#[test]
fn first_observation_and_reenabled_members_never_owe_the_start_of_the_minute() {
    for cold in [false, true] {
        let mut auth = fixture();
        let mut history = collector();
        auth.seed_node([1; 32], Zone::Global, "relay");
        if !cold {
            history.record(&auth.store, MIDNIGHT - MINUTE, Outcome::AccountCreated);
            commit(&mut history, &mut auth.store, MIDNIGHT - MINUTE);
            let mut node = auth.seed_node([1; 32], Zone::Global, "relay");
            node.set_state(crate::fleet::NodeState::Disabled).unwrap();
            node.set_state(crate::fleet::NodeState::Active).unwrap();
            save(&mut auth.store, &key("node", &node.key), &node).unwrap();
            history.members_changed(&auth.store, MIDNIGHT);
        }
        let store = &mut auth.store;
        for offset in [59, 119, 179] {
            history.record(store, MIDNIGHT + offset, Outcome::AccountCreated);
        }
        let first = MIDNIGHT + 181;
        history.record(store, first, relay(1, first, 1, None).into());
        commit(&mut history, store, MIDNIGHT + 3 * MINUTE);
        let rows = json!(
            history
                .compare(store, MIDNIGHT + 4 * MINUTE, Range::Hours, MIDNIGHT)
                .unwrap()
        );
        assert_eq!(
            rows[URL_SAFE_NO_PAD.encode([1; 32])]["coverage"]["timeout_seconds"],
            Value::Null
        );
    }
}

#[test]
fn twenty_nodes_cost_three_writes_and_retry_only_commits_closed_minutes_once() {
    let mut auth = fixture();
    let mut history = collector();
    for id in 1..=20 {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    for id in 1..=20 {
        history.record(
            &auth.store,
            MIDNIGHT,
            relay(id, MIDNIGHT, 1, Some(15)).into(),
        );
    }
    let store = &mut auth.store;
    let now = MIDNIGHT + MINUTE;
    history.record(store, now, Outcome::AccountCreated);
    let writes = store.put_count;
    history.persist(&mut store.clone(), MIDNIGHT).unwrap();
    commit(&mut history, store, MIDNIGHT);
    commit(&mut history, store, MIDNIGHT);
    assert_eq!(store.put_count - writes, 3);
    let day = json!(collector().today(store, now).unwrap());
    assert_eq!(day["relay"]["traffic"]["egress_bytes"], "300");
    assert_eq!(day["api"]["accounts_created"], 0);
    assert_eq!(
        history
            .today(store, now)
            .unwrap()
            .api
            .unwrap()
            .accounts_created,
        1
    );
}

#[test]
fn retry_keeps_the_nodes_enabled_when_the_minute_started() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let mut history = collector();
    history.record(&auth.store, MIDNIGHT, relay(1, MIDNIGHT, 1, Some(0)).into());
    history.persist(&mut auth.store.clone(), MIDNIGHT).unwrap();

    auth.seed_node([2; 32], Zone::Global, "relay");
    history.members_changed(&auth.store, MIDNIGHT + MINUTE);
    let next = MIDNIGHT + MINUTE;
    history.record(&auth.store, next, relay(1, next, 1, Some(0)).into());
    commit(&mut history, &mut auth.store, next);
    let rows = history
        .compare(&auth.store, next + MINUTE, Range::Hours, MIDNIGHT)
        .unwrap();
    let coverage = |id| {
        rows[&URL_SAFE_NO_PAD.encode([id; 32])]
            .coverage
            .as_ref()
            .unwrap()
            .observed_minutes
    };
    assert_eq!(coverage(1), 2);
    assert_eq!(coverage(2), 1);
}
