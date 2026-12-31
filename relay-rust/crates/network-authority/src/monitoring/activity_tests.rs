use super::*;
use serde_json::json;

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
        json!([{"at":MIDNIGHT+33,"operation":"registration_send_email","service":"registration","count":2}])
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
    assert_eq!(silent["coverage"]["timeout_seconds"], 120);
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
    assert_eq!(history.persist(store, later - MINUTE).unwrap(), 0);
    assert_eq!(store.put_count, writes);
    history.record(store, later, Outcome::AccountCreated);
    commit(&mut history, store, later);
    let day = json!(history.today(store, later + MINUTE).unwrap());
    assert_eq!(day["observation"], json!({"expected":17,"collected":2}));
    assert_eq!(day["coverage"]["timed_out_nodes"], 0);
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
    history.invalidate_members();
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
