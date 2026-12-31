use super::*;
use crate::fleet::topology::MAX_NODES;
use std::{hint::black_box, time::Instant};

// Opt in with a release build. Host scheduling and SQLite are deliberately
// outside this baseline so it can run without a deployed Worker.
#[test]
#[ignore = "local monitoring performance baseline"]
fn monitoring_baseline() {
    for count in [1, 16, MAX_NODES] {
        let mut authority = fixture();
        let ids = (0..count).map(|id| {
            let mut key = [1; 32];
            key[0] = u8::try_from(id).unwrap();
            key
        });
        for id in ids.clone() {
            authority.seed_node(id, Zone::Global, "relay");
        }
        let store = &mut authority.store;
        roster::initialize(store, MIDNIGHT).unwrap();
        let mut history = collector(MIDNIGHT);
        let mut samples = Vec::new();
        for offset in 0..60 {
            let at = MIDNIGHT + offset * MINUTE;
            for id in ids.clone() {
                let mut sample = relay(id[0], at, 1, Some(1024));
                sample.node = id;
                history.record(at, sample.into());
            }
            store.reset_reads();
            let writes = store.put_count;
            let start = Instant::now();
            commit(&mut history, store, at);
            samples.push(start.elapsed());
            if offset > 0 {
                let rows = 2 * (count + 1);
                assert_eq!(store.read_counts.borrow().values().sum::<usize>(), rows);
                assert_eq!(store.put_count - writes, rows);
            }
        }
        let bytes = stored_bytes(store);
        samples.sort_unstable();
        println!(
            "nodes={count} flush_p50={:?} flush_p95={:?} gets=puts={} monitor_bytes={bytes}",
            samples[30],
            samples[57],
            2 * (count + 1)
        );
        let writes = store.put_count;
        store.reset_reads();
        let start = Instant::now();
        while let Some(end) = history.next_idle_checkpoint() {
            commit(&mut history, store, end - MINUTE);
        }
        let elapsed = start.elapsed();
        let puts = store.put_count - writes;
        let gets = store.read_counts.borrow().values().sum::<usize>();
        let growth = stored_bytes(store) - bytes;
        println!("nodes={count} idle_30m={elapsed:?} gets={gets} puts={puts} added_bytes={growth}");
    }
    for operation in [Operation::Login, Operation::RefreshTicket] {
        request_baseline(operation);
    }
}

fn stored_bytes(store: &Memory) -> usize {
    store
        .records
        .iter()
        .filter(|(key, _)| key.starts_with("monitor/"))
        .map(|(key, value)| key.len() + value.len())
        .sum()
}

fn request_baseline(operation: Operation) {
    let mut history = collector(MIDNIGHT);
    let mut activity = Activity::new(MIDNIGHT);
    let secret = setup_secret(1);
    let verifier = test_verifier("correct");
    let mut samples = [Vec::new(), Vec::new()];
    // Alternate order to avoid attributing warm caches to instrumentation.
    for i in 0..500 {
        let mut authority = fixture();
        authority
            .register_with_password("source", registration(1), "alice", "correct")
            .unwrap();
        for monitored in [i % 2 == 0, i % 2 != 0] {
            let start = Instant::now();
            let session = match operation {
                Operation::Login => authority.login("home", "alice", &verifier),
                Operation::RefreshTicket => authority.refresh(&secret),
                _ => unreachable!(),
            };
            black_box(session.unwrap());
            if monitored {
                let outcome = Outcome::Response(operation, 200);
                activity.record(MIDNIGHT, outcome);
                history.record(MIDNIGHT, outcome);
            }
            samples[usize::from(monitored)].push(start.elapsed());
        }
    }
    black_box((history, activity));
    for (monitored, mut times) in samples.into_iter().enumerate() {
        times.sort_unstable();
        println!(
            "{operation:?} monitored={monitored} p50={:?} p95={:?}",
            times[250], times[475]
        );
    }
}
