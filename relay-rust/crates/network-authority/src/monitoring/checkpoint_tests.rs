use super::*;
use serde_json::{Value, json};

fn checkpoint(history: &mut History, store: &mut Memory, now: u64) -> usize {
    let saved = history.checkpoint(store, now).unwrap();
    history.checkpoint_committed(saved)
}

fn beat(auth: &mut Authority<Memory, Clock>, id: u8, at: u64) -> Outcome {
    let heartbeat = NodeHeartbeat {
        created_at: at,
        reported_at: at,
        build: None,
        load: Load {
            relay_budget: None,
            applied_policy_version: 1,
            resident_shares: 1,
            active_sessions: 1,
            wire_bytes: at,
            forwarded_bytes: 0,
            admission_refusals: at / MINUTE,
            connections: None,
        },
    };
    Outcome::RelayStatus(
        auth.record_heartbeat([id; 32], Some(1), Some(400), heartbeat)
            .unwrap()
            .unwrap(),
    )
}

fn views(history: &History, store: &Memory, now: u64) -> Value {
    json!([
        history.activity(store, now),
        history.today(store, now).unwrap(),
        history.report(store, now, Range::Hours, None).unwrap(),
        history.report(store, now, Range::Days, None).unwrap(),
        history.compare(store, now, Range::Hours, MIDNIGHT).unwrap(),
    ])
}

#[test]
fn sparse_heartbeats_survive_sleep_between_every_request_and_roll_over_once() {
    let mut auth = fixture();
    for id in 1..=3 {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    for minute in 0..3 {
        for (id, offset) in [(1, 10), (2, 25), (3, 50)] {
            let at = MIDNIGHT + minute * MINUTE + offset;
            let mut history = History::restore(&auth.store).unwrap();
            let status = beat(&mut auth, id, at);
            let store = &mut auth.store;
            history.record(store, at, status);
            if id == 1 {
                assert_eq!(history.save_delay(at), Some(0));
                assert_eq!(checkpoint(&mut history, store, at), usize::from(minute > 0));
            }
            assert_eq!(history.save_delay(at), None);
            let cold = History::restore(store).unwrap();
            assert_eq!(views(&cold, store, at), views(&history, store, at));
        }
    }
    let store = &mut auth.store;
    let end = MIDNIGHT + 3 * MINUTE;
    let mut history = History::restore(store).unwrap();
    let expected = views(&history, store, end);
    assert_eq!(expected[1]["api"]["requests"], 9);
    assert_eq!(expected[1]["observation"]["collected"], 3);
    assert_eq!(expected[1]["relay"]["traffic"]["egress_bytes"], "360");
    assert_eq!(expected[1]["coverage"]["heartbeat_minutes"], 3);
    assert_eq!(history.save_delay(end), Some(0));
    assert_eq!(checkpoint(&mut history, store, end), 1);
    let cold = History::restore(store).unwrap();
    assert_eq!(views(&cold, store, end), expected);
    assert_eq!(cold.save_delay(end), None);
}

#[test]
fn twenty_regular_statuses_share_one_open_snapshot_without_holding_a_timer() {
    let mut auth = fixture();
    for id in 1..=20 {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    let mut history = collector();
    let writes = auth.store.put_count;
    for id in 1..=20 {
        let at = MIDNIGHT + (u64::from(id) - 1) * 3;
        let status = beat(&mut auth, id, at);
        history.record(&auth.store, at, status);
        if id == 1 {
            assert_eq!(history.save_delay(at), Some(0));
            checkpoint(&mut history, &mut auth.store, at);
        }
        assert_eq!(history.save_delay(at), None);
    }
    assert_eq!(auth.store.put_count - writes, 20 + 1);
    let mut cold = History::restore(&auth.store).unwrap();
    let end = MIDNIGHT + MINUTE;
    assert_eq!(
        views(&cold, &auth.store, end),
        views(&history, &auth.store, end)
    );
    checkpoint(&mut cold, &mut auth.store, end);
    assert_eq!(auth.store.put_count - writes, 20 + 1 + 3);
}

#[test]
fn isolated_api_failure_survives_sleep_and_hourly_maintenance_without_new_traffic() {
    let mut store = Memory::default();
    let mut history = collector();
    let at = MIDNIGHT - 12;
    history.record(&store, at, Outcome::HandlerError(Operation::RefreshTicket));
    assert_eq!(history.save_delay(at), Some(0));
    assert_eq!(checkpoint(&mut history, &mut store, at), 0);
    assert_eq!(history.save_delay(at), None);
    let mut cold = History::restore(&store).unwrap();
    let before = views(&cold, &store, MIDNIGHT);
    assert_eq!(before[0]["last_errors"][0]["at"], at);
    assert_eq!(before[0]["total"]["server_errors"], 1);
    assert_eq!(cold.save_delay(MIDNIGHT), Some(0));
    // A transaction callback can succeed and still be rolled back by the host.
    cold.checkpoint(&mut store.clone(), MIDNIGHT).unwrap();
    assert_eq!(
        views(&History::restore(&store).unwrap(), &store, MIDNIGHT),
        before
    );
    assert_eq!(checkpoint(&mut cold, &mut store, MIDNIGHT), 1);
    let restored = History::restore(&store).unwrap();
    assert_eq!(views(&restored, &store, MIDNIGHT), before);
    assert_eq!(restored.save_delay(MIDNIGHT + 3600), None);
}

#[test]
fn bursts_have_a_fixed_trailing_deadline_and_repeated_beats_preserve_the_aggregate() {
    let mut auth = fixture();
    auth.seed_node([1; 32], Zone::Global, "relay");
    let mut history = collector();
    let first = beat(&mut auth, 1, MIDNIGHT);
    history.record(&auth.store, MIDNIGHT, first);
    checkpoint(&mut history, &mut auth.store, MIDNIGHT);
    let duplicate = beat(&mut auth, 1, MIDNIGHT);
    history.record(&auth.store, MIDNIGHT, duplicate);
    let delay = history.save_delay(MIDNIGHT).unwrap();
    assert!(delay > 0 && delay < MINUTE);
    for offset in 0..delay {
        let at = MIDNIGHT + offset;
        for _ in 0..10 {
            history.record(&auth.store, at, Outcome::Response(Operation::Login, 200));
        }
        assert_eq!(history.save_delay(at), Some(delay - offset));
    }
    let now = MIDNIGHT + delay;
    assert_eq!(history.save_delay(now), Some(0));
    let before = views(&history, &auth.store, now);
    assert_eq!(before[0]["total"]["requests"], 2 + 10 * delay);
    assert_eq!(before[0]["minutes"][14]["relay"]["active_sessions"], 1);
    checkpoint(&mut history, &mut auth.store, now);
    assert_eq!(history.save_delay(now), None);
    assert_eq!(
        views(&History::restore(&auth.store).unwrap(), &auth.store, now),
        before
    );
}
