use super::*;
use serde_json::{Value, json};

const HOUR: u64 = 60 * MINUTE;

fn summary(history: &History, store: &Memory, now: u64) -> Value {
    let report = history.report(store, now, Range::Hours, None).unwrap();
    json!(report.capacity)
}

#[test]
fn concurrent_bursts_keep_separate_peaks_and_never_change_fleet_rates() {
    let mut auth = fixture();
    let mut history = collector();
    for id in [1, 2] {
        auth.seed_node([id; 32], Zone::Global, "relay");
    }
    for id in [1, 2] {
        let mut sample = relay(id, MIDNIGHT, 1, Some(125_000_000));
        sample.peak_5s_egress_bps = Some(200_000_000);
        sample.capacity_mbps = 200;
        history.record(&auth.store, MIDNIGHT, sample.into());
    }
    let store = &mut auth.store;
    let live = summary(&history, store, MIDNIGHT);
    let rows = live["leaders"].as_array().unwrap();
    assert_eq!(rows.len(), 2);
    for (id, row) in [1, 2].into_iter().zip(rows) {
        assert_eq!(row["alias"], format!("n{id:02x}{id:02x}"));
        assert_eq!(row["node_key"], URL_SAFE_NO_PAD.encode([id; 32]));
        assert_eq!(row["high_load_seconds"], 0);
        assert_eq!(
            row["peak"],
            json!({
                "start": MIDNIGHT, "window": "fiveSeconds", "bps": 200_000_000, "capacity_mbps": 200,
            })
        );
    }
    commit(&mut history, store, MIDNIGHT);
    store.reset_reads();
    let writes = store.put_count;
    let now = MIDNIGHT + MINUTE;
    let mut report = history.report(store, now, Range::Hours, None).unwrap();
    assert_eq!(json!(report.capacity), live);
    let traffic = report
        .periods
        .pop()
        .unwrap()
        .relay
        .unwrap()
        .traffic
        .unwrap();
    assert_eq!(traffic.peak_egress_bps, 33_333_334);
    assert_eq!(traffic.high_load_seconds, 0);
    assert_window_read(store, "monitor/h/", 24);
    assert_eq!(store.put_count, writes);
    for (range, node) in [(Range::Days, None), (Range::Hours, Some(&[1; 32]))] {
        assert!(
            history
                .report(store, now, range, node)
                .unwrap()
                .capacity
                .is_none()
        );
    }
}

#[test]
fn peak_ratio_survives_resize_and_duration_includes_hours_outside_the_leaders() {
    let mut history = collector();
    let mut store = Memory::default();
    for (id, bytes) in [
        (1, 6_750_000),
        (2, 7_500_000),
        (3, 7_250_000),
        (4, 7_000_000),
    ] {
        history.record(&store, MIDNIGHT, relay(id, MIDNIGHT, 1, Some(bytes)).into());
    }
    commit(&mut history, &mut store, MIDNIGHT);
    let early = summary(&history, &store, MIDNIGHT + MINUTE);
    let rows = early["leaders"].as_array().unwrap();
    assert_eq!(rows.len(), 3);
    assert!(
        rows.iter()
            .all(|row| row["node_key"] != URL_SAFE_NO_PAD.encode([1; 32]))
    );

    let next = MIDNIGHT + HOUR;
    let mut resized = relay(1, next + 30, 1, Some(15_000_000));
    resized.capacity_mbps = 4;
    resized.peak_5s_egress_bps = Some(3_000_000);
    for sample in [
        relay(1, next, 1, Some(9_000_000)),
        resized,
        relay(2, next, 1, Some(7_500_000)),
    ] {
        history.record(&store, sample.reported_at, sample.into());
    }
    let live = summary(&history, &store, next + 30);
    let rows = live["leaders"].as_array().unwrap();
    assert_eq!(rows.len(), 3);
    let winner = &rows[0];
    assert_eq!(winner["node_key"], URL_SAFE_NO_PAD.encode([1; 32]));
    assert_eq!(winner["high_load_seconds"], 120);
    assert_eq!(
        winner["peak"],
        json!({
            "start": next, "window": "heartbeat", "bps": 1_200_000, "capacity_mbps": 1,
        })
    );
    assert_eq!(rows[1]["peak"]["start"], next);
    assert_eq!(rows[2]["node_key"], URL_SAFE_NO_PAD.encode([3; 32]));
    commit(&mut history, &mut store, next);
    let cold = collector();
    assert_eq!(summary(&cold, &store, next + MINUTE), live);
    let expired = summary(&cold, &store, MIDNIGHT + DAY_SECONDS);
    assert_eq!(expired["leaders"][0]["high_load_seconds"], 60);
    assert_eq!(expired["leaders"].as_array().unwrap().len(), 2);
}

#[test]
fn accumulated_high_load_outranks_bursts_before_the_cutoff() {
    const BYTES_PER_PERCENT: u64 = 1_000_000 * MINUTE / 8 / 100;
    let mut history = collector();
    let mut store = Memory::default();
    for (offset, id, percent, peak) in [
        (0, 1, 85, None),
        (0, 2, 95, None),
        (0, 3, 100, None),
        (0, 4, 10, Some(1_200_000)),
        (HOUR, 1, 85, None),
    ] {
        let at = MIDNIGHT + offset;
        let mut sample = relay(id, at, 1, Some(percent * BYTES_PER_PERCENT));
        sample.peak_5s_egress_bps = peak;
        history.record(&store, at, sample.into());
    }
    let now = MIDNIGHT + HOUR;
    let live = summary(&history, &store, now);
    let rows = live["leaders"].as_array().unwrap();
    assert_eq!(rows.len(), 3);
    for (row, (id, seconds)) in rows.iter().zip([(1, 2 * MINUTE), (3, MINUTE), (2, MINUTE)]) {
        assert_eq!(row["node_key"], URL_SAFE_NO_PAD.encode([id; 32]));
        assert_eq!(row["high_load_seconds"], seconds);
    }
    commit(&mut history, &mut store, now);
    assert_eq!(summary(&collector(), &store, now + MINUTE), live);
}

#[test]
fn missing_intervals_are_distinct_from_zero() {
    let mut history = collector();
    let store = Memory::default();
    let now = MIDNIGHT;
    let mut burst = relay(2, now, 1, None);
    burst.peak_5s_egress_bps = Some(1_500_000);
    for sample in [burst, relay(3, now, 1, Some(0)), relay(4, now, 1, None)] {
        history.record(&store, now, sample.into());
    }
    let data = summary(&history, &store, now);
    let rows = data["leaders"].as_array().unwrap();
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0]["high_load_seconds"], Value::Null);
    assert_eq!(rows[1]["peak"]["bps"], 0);
    assert_eq!(rows[1]["high_load_seconds"], 0);
}
