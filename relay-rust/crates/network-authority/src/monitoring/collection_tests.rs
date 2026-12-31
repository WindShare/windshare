use super::*;
use serde_json::json;

const HOUR: u64 = 60 * MINUTE;

#[test]
fn unknown_minutes_join_across_empty_periods_but_never_prove_a_timeout() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - 11 * MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = History::new(first);
    history.record(first, Outcome::from(relay(1, first, 1, Some(7))));
    commit(&mut history, store, first);
    let recovery = MIDNIGHT + HOUR + 10 * MINUTE;
    let mut history = History::new(recovery);
    history.record(recovery, Outcome::from(relay(1, recovery, 1, Some(7))));
    let now = recovery + MINUTE;
    let check = |history: &History, store: &Memory| {
        for range in [Range::Hours, Range::Days] {
            let report = history.report(store, now, range, None).unwrap();
            assert_eq!(
                json!(report.longest_gaps),
                json!({"unknown": {"start": first + MINUTE, "end": recovery}})
            );
            assert!(
                report
                    .periods
                    .iter()
                    .filter_map(|p| p.coverage.as_ref())
                    .all(|c| c.timeout_seconds.unwrap_or_default() == 0)
            );
            let detail = history.report(store, now, range, Some(&node.key)).unwrap();
            assert!(detail.longest_gaps.is_none() && detail.longest_timeout.is_none());
        }
    };
    check(&history, store);
    commit(&mut history, store, recovery);
    check(&History::new(now), store);
}

#[test]
fn dropped_minutes_join_across_midnight_and_split_equal_unknown_runs() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - 4 * MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = History::new(first);
    // Six newer batches evict the two at midnight. Idle minutes on
    // either side carry no evidence that a batch was ever created.
    for at in [MIDNIGHT - MINUTE, MIDNIGHT] {
        history.record(at, Outcome::AccountCreated);
    }
    for i in 4..10 {
        history.record(MIDNIGHT + i * MINUTE, Outcome::AccountCreated);
    }
    let now = MIDNIGHT + 10 * MINUTE;
    let check = |history: &History, store: &Memory| {
        for range in [Range::Hours, Range::Days] {
            let report = history.report(store, now, range, None).unwrap();
            assert_eq!(
                json!(report.longest_gaps),
                json!({
                    "lost": {"start": MIDNIGHT - MINUTE, "end": MIDNIGHT + MINUTE},
                    "unknown": {"start": MIDNIGHT + MINUTE, "end": MIDNIGHT + 4 * MINUTE}
                })
            );
        }
    };
    check(&history, store);
    commit(&mut history, store, now - MINUTE);
    check(&History::new(now), store);
}

#[test]
fn observation_gaps_exclude_inactive_and_open_minutes_and_clip_to_retention() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let id = key("node", &node.key);
    roster::initialize(store, MIDNIGHT + 1).unwrap();
    store.delete(&id).unwrap();
    roster::reconcile(store, MIDNIGHT + 3 * MINUTE + 1).unwrap();
    save(store, &id, &node).unwrap();
    roster::reconcile(store, MIDNIGHT + 8 * MINUTE).unwrap();
    let history = History::default();
    let gaps = |now| {
        json!(
            history
                .report(store, now, Range::Hours, None)
                .unwrap()
                .longest_gaps
        )
    };
    assert_eq!(gaps(MIDNIGHT + MINUTE + 1), json!(null));
    assert_eq!(
        gaps(MIDNIGHT + 9 * MINUTE + 59),
        json!({"unknown": {"start": MIDNIGHT + MINUTE, "end": MIDNIGHT + 3 * MINUTE}})
    );
    let now = MIDNIGHT + DAY_SECONDS;
    assert_eq!(
        gaps(now + 1),
        json!({"unknown": {"start": MIDNIGHT + HOUR, "end": now}})
    );
}

#[test]
fn damaged_node_projection_starts_a_fresh_baseline_without_poisoning_fleet_data() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = History::new(MIDNIGHT);
    history.record(MIDNIGHT, Outcome::from(relay(1, MIDNIGHT, 0, Some(0))));
    commit(&mut history, store, MIDNIGHT);
    let period = format!("monitor/d/{MIDNIGHT:020}");
    store.put(&key(&period, &node.key), "bad").unwrap();
    let read = |store: &Memory, now| {
        let rows = History::new(now)
            .compare(store, now, Range::Days, MIDNIGHT)
            .unwrap();
        json!(rows[&node.spec.node_key].coverage)
    };
    let second = MIDNIGHT + MINUTE;
    let damaged = read(store, second);
    assert_eq!(damaged["collection"]["unknown"], 1);
    assert!(damaged["longest_timeout"].is_null());
    history.record(second, Outcome::from(relay(1, second, 0, Some(0))));
    history.record(second + MINUTE, Outcome::AccountCreated);
    commit(&mut history, store, second + MINUTE);
    let now = second + 2 * MINUTE;
    let repaired = read(store, now);
    assert_eq!(repaired["collection"]["unknown"], 1);
    assert_eq!(repaired["sampled_minutes"], 1);
    assert!(repaired["longest_timeout"].is_null());
    assert_eq!(repaired["timeout_seconds"], 0);
    assert_eq!(
        history
            .today(store, now)
            .unwrap()
            .coverage
            .unwrap()
            .heartbeat_minutes,
        2
    );
    store.put(&format!("{period}/fleet"), "bad").unwrap();
    let missing_evidence = read(store, now);
    assert_eq!(missing_evidence["collection"]["unknown"], 3);
    assert_eq!(missing_evidence["heartbeat_minutes"], 0);
    assert!(missing_evidence["longest_timeout"].is_null());
}

#[test]
fn failed_transactions_are_retried_by_period_without_replaying_or_sealing_open_data() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = History::new(first);
    let writes = store.put_count;
    let now = MIDNIGHT + 2 * MINUTE;
    for at in [first, MIDNIGHT, MIDNIGHT + MINUTE, now] {
        history.record(at, Outcome::from(relay(1, at, 0, Some(7))));
        history.record(at, Outcome::AccountCreated);
        // A successful transaction callback may still be rolled back by the host.
        if at <= MIDNIGHT {
            history.persist(&mut store.clone(), at).unwrap();
        }
    }
    let pending = json!(history.report(store, now, Range::Days, None).unwrap());
    let through = now - MINUTE;
    assert_eq!(history.persist(store, through).unwrap(), 3);
    history.committed(through);
    // An older retry wakes after the successful catch-up.
    assert_eq!(history.persist(store, first).unwrap(), 0);
    assert_eq!(store.put_count - writes, 2 * 2 * 2);
    assert_eq!(
        pending,
        json!(history.report(store, now, Range::Days, None).unwrap())
    );
    let mut rows = History::new(now)
        .report(store, now, Range::Hours, None)
        .unwrap()
        .periods;
    for n in [2, 1] {
        let period = rows.pop().unwrap();
        assert_eq!(period.api_coverage.unwrap().collected, n);
        assert_eq!(period.api.unwrap().accounts_created, n);
        assert_eq!(
            period.relay.unwrap().traffic.unwrap().egress_bytes,
            (n * 7).to_string()
        );
        let coverage = period.coverage.unwrap();
        assert_eq!(coverage.collection.collected, n);
        assert_eq!(coverage.heartbeat_minutes, n);
    }
}

#[test]
fn dropped_batches_remain_distinct_from_empty_and_zero_after_recovery() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = History::new(first);
    // Five deferred batches and the current minute fit. The seventh
    // nonempty minute displaces exactly the oldest batch.
    let count = 7;
    for i in 0..count {
        let at = first + i * MINUTE;
        history.record(at, Outcome::from(relay(1, at, 0, Some(0))));
    }
    let now = first + count * MINUTE;
    let pending = json!(history.report(store, now, Range::Days, None).unwrap());
    commit(&mut history, store, now - MINUTE);
    let history = History::new(now);
    assert_eq!(
        pending,
        json!(history.report(store, now, Range::Days, None).unwrap())
    );
    for (range, width) in [(Range::Hours, HOUR), (Range::Days, DAY_SECONDS)] {
        let mut periods = history.report(store, now, range, None).unwrap().periods;
        let current = periods.pop().unwrap();
        assert_eq!(current.api.unwrap().total.requests, count - 1);
        assert_eq!(current.relay.unwrap().traffic.unwrap().egress_bytes, "0");
        let earlier = periods.pop().unwrap();
        assert!(earlier.api.is_none() && earlier.relay.is_none());
        let api = earlier.api_coverage.unwrap();
        assert_eq!(api.lost, 1);
        assert_eq!(api.unknown, width / MINUTE - 1);
        let fleet = json!(earlier.coverage);
        assert_eq!(fleet["collection"]["lost"], 1);
        assert_eq!(fleet["collection"]["unknown"], 0);
        assert_eq!(fleet["timed_out_nodes"], 0);
        let rows = history
            .compare(store, now, range, MIDNIGHT - width)
            .unwrap();
        let detail = json!(rows[&node.spec.node_key].coverage);
        assert_eq!(detail["collection"]["lost"], 1);
        assert!(detail["longest_timeout"].is_null());
    }
}

#[test]
fn restart_and_unproven_minutes_split_gaps_but_do_not_hide_confirmed_silence() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = History::new(MIDNIGHT);
    history.record(MIDNIGHT, Outcome::from(relay(1, MIDNIGHT, 1, Some(7))));
    // Eviction before commit, followed by a mid-minute startup.
    let restart = MIDNIGHT + MINUTE + 1;
    let mut history = History::new(restart);
    history.record(restart, Outcome::AccountCreated);
    for i in [2, 3, 5, 6, 7, 8] {
        history.record(
            MIDNIGHT + i * MINUTE,
            Outcome::Response(Service::Login, 200),
        );
        commit(&mut history, store, MIDNIGHT + i * MINUTE);
    }
    let now = MIDNIGHT + 9 * MINUTE;
    let history = History::new(now);
    let today = history.today(store, now).unwrap();
    assert_eq!(today.api.unwrap().accounts_created, 1);
    assert_eq!(today.api_coverage.unwrap().unknown, 3);
    let fleet = json!(today.coverage);
    assert_eq!(fleet["timed_out_nodes"], 1);
    assert_eq!(fleet["collection"]["collected"], 6);
    assert_eq!(fleet["timeout_seconds"], MINUTE);
    let nodes = history.compare(store, now, Range::Days, MIDNIGHT).unwrap();
    let detail = json!(nodes[&node.spec.node_key].coverage);
    assert_eq!(detail["collection"]["unknown"], 3);
    assert_eq!(detail["collection"]["lost"], 0);
    assert_eq!(
        detail["longest_timeout"],
        json!({"start": MIDNIGHT + 8 * MINUTE, "end": now})
    );
}
