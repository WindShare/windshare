use super::*;
use crate::nodes::REPORT_STALE_SECONDS;
use serde_json::json;

const HOUR: u64 = 60 * MINUTE;

#[test]
fn startup_in_the_final_fraction_of_a_minute_keeps_its_receipts_unverified() {
    let at = MIDNIGHT + MINUTE - 1;
    let mut history = History::new(std::time::Duration::new(at, 999_000_000));
    let mut store = Memory::default();
    history.record(at, Outcome::AccountCreated);
    commit(&mut history, &mut store, MIDNIGHT);
    let row = history.today(&store, at + 1).unwrap();
    assert_eq!(row.api.unwrap().accounts_created, 1);
    assert_eq!(row.api_coverage.unwrap().unknown, 1);
}

#[test]
fn idle_watch_follows_committed_heartbeats_only_and_expires_without_traffic() {
    let mut authority = fixture();
    authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = collector(MIDNIGHT + 1);
    history.record(MIDNIGHT + 1, Outcome::AccountCreated);
    commit(&mut history, store, MIDNIGHT);
    assert_eq!(history.next_idle_checkpoint(), None);

    let at = MIDNIGHT + MINUTE;
    history.record(at, relay(1, at, 1, None).into());
    history.persist(&mut store.clone(), at).unwrap();
    assert_eq!(history.next_idle_checkpoint(), None);
    commit(&mut history, store, at);
    let first = history.next_idle_checkpoint().unwrap();
    let last = at + MINUTE;
    history.record(last, relay(1, last, 1, None).into());
    commit(&mut history, store, last);
    assert!(history.next_idle_checkpoint().unwrap() > first);
    let writes = store.put_count;
    let mut now = last + MINUTE;
    while let Some(end) = history.next_idle_checkpoint() {
        assert!(now < end && end <= last + 31 * MINUTE);
        commit(&mut history, store, end - MINUTE);
        now = end;
    }
    assert_eq!(now, last + 31 * MINUTE);
    assert_eq!(store.put_count - writes, 6 * 2);
    let saved = collector(now).today(store, now).unwrap();
    let coverage = saved.coverage.unwrap();
    assert_eq!(coverage.collection.unknown, 1);
    assert_eq!(
        coverage.timeout_seconds,
        Some(now - last - REPORT_STALE_SECONDS)
    );
    assert_eq!(saved.api.unwrap().total.requests, 3);
    // A stale timer or delayed receipt cannot reopen the quiet interval.
    assert!(
        history
            .record(now, relay(1, last + MINUTE, 1, None).into())
            .is_none()
    );
    commit(&mut history, store, first - MINUTE);
    assert_eq!(history.next_idle_checkpoint(), None);
    assert_eq!(store.put_count - writes, 6 * 2);
}

#[test]
fn fleet_silence_and_recovery_are_independent_of_api_traffic() {
    let first = MIDNIGHT - 10 * MINUTE;
    let recovery = MIDNIGHT + 10 * MINUTE;
    let now = recovery + MINUTE;
    for busy in [false, true] {
        let mut authority = fixture();
        for id in [1, 2] {
            authority.seed_node([id; 32], Zone::Global, "relay");
        }
        let store = &mut authority.store;
        roster::initialize(store, first).unwrap();
        let mut history = collector(first);
        for (id, sent) in [(1, first + 5), (2, first + 35)] {
            history.record(sent, relay(id, sent, 1, None).into());
        }
        if busy {
            for at in (first..recovery).step_by(usize::try_from(MINUTE).unwrap()) {
                history.record(at, Outcome::Response(Operation::Login, 200));
                commit(&mut history, store, at);
            }
        }
        for (id, sent) in [(1, recovery + 9), (2, recovery + 43)] {
            history.record(sent, relay(id, sent, 1, None).into());
        }
        let check = |history: &History, store: &Memory| {
            for range in [Range::Hours, Range::Days] {
                let fleet = history.report(store, now, range, None).unwrap();
                assert!(fleet.longest_gaps.is_none());
                let timeout: u64 = fleet
                    .periods
                    .iter()
                    .filter_map(|p| p.coverage.as_ref()?.timeout_seconds)
                    .sum();
                assert_eq!(timeout, recovery + 43 - (first + 5 + REPORT_STALE_SECONDS));
                let detail = history.report(store, now, range, Some(&[1; 32])).unwrap();
                assert_eq!(
                    json!(detail.longest_timeout),
                    json!({"start": first + 5 + REPORT_STALE_SECONDS, "end": recovery + 9})
                );
                let rows = history.compare(store, now, range, MIDNIGHT).unwrap();
                assert_eq!(
                    rows[&URL_SAFE_NO_PAD.encode([2; 32])]
                        .coverage
                        .as_ref()
                        .unwrap()
                        .timeout_seconds,
                    Some(recovery + 43 - MIDNIGHT)
                );
            }
        };
        check(&history, store);
        history.persist(&mut store.clone(), recovery).unwrap();
        commit(&mut history, store, recovery);
        check(&collector(now), store);
    }
}

#[test]
fn empty_utc_buckets_are_written_once_without_fabricating_relay_samples() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let first = MIDNIGHT - MINUTE;
    roster::initialize(store, first).unwrap();
    let mut history = collector(first);
    history.record(first, relay(1, first, 2, Some(7)).into());
    commit(&mut history, store, first);
    let now = MIDNIGHT + HOUR + 2 * MINUTE;
    let writes = store.put_count;
    let preview = json!(history.report(store, now, Range::Hours, None).unwrap());
    assert_eq!(store.put_count, writes);
    commit(&mut history, store, now - MINUTE);
    assert_eq!(store.put_count - writes, 3);
    let history = collector(now);
    assert_eq!(
        preview,
        json!(history.report(store, now, Range::Hours, None).unwrap())
    );
    let today = history.today(store, now).unwrap();
    let api = today.api.unwrap();
    assert_eq!((api.total.requests, api.accounts_created), (0, 0));
    assert!(api.services.is_empty() && today.relay.is_none());
    assert_eq!(today.api_coverage.unwrap().collected, 62);
    let nodes = history.compare(store, now, Range::Hours, MIDNIGHT).unwrap();
    let row = &nodes[&node.spec.node_key];
    assert!(row.relay.is_none() && row.api.is_none());
    assert_eq!(
        row.coverage.as_ref().unwrap().timeout_seconds,
        Some(HOUR - 2 * MINUTE)
    );
    assert!(preview["periods"][0]["api"].is_null());
}

#[test]
fn retirement_and_reenrollment_inside_silence_each_clip_the_timeout() {
    let mut authority = fixture();
    let node = authority.seed_node([1; 32], Zone::Global, "relay");
    let store = &mut authority.store;
    let id = key("node", &node.key);
    roster::initialize(store, MIDNIGHT).unwrap();
    let mut history = collector(MIDNIGHT);
    store.delete(&id).unwrap();
    roster::reconcile(store, MIDNIGHT + 6 * MINUTE).unwrap();
    save(store, &id, &node).unwrap();
    roster::reconcile(store, MIDNIGHT + 9 * MINUTE).unwrap();
    let now = MIDNIGHT + 17 * MINUTE;
    commit(&mut history, store, now - MINUTE);
    let report = history
        .report(store, now, Range::Days, Some(&node.key))
        .unwrap();
    assert_eq!(
        json!(report.longest_timeout),
        json!({"start": MIDNIGHT + 12 * MINUTE, "end": now})
    );
    let coverage = history.today(store, now).unwrap().coverage.unwrap();
    assert_eq!(coverage.collection.collected, 14);
    assert_eq!(coverage.timeout_seconds, Some(8 * MINUTE));
}
