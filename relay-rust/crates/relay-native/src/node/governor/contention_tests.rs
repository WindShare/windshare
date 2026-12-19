use super::*;

const ACCOUNT: AccountId = [1; 16];

fn measure(origin_ms: u64, ranges: &[(u64, u64)]) -> Vec<PrioritySpan> {
    let start = Instant::now();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(origin_ms + ms),
    };
    let mut tracker = Episodes::default();
    let mut spans = Vec::new();
    for &(from, to) in ranges {
        for ms in (from..to).step_by(5) {
            spans.extend(tracker.observe(sample(ms), Pressure::Saturated, &[ACCOUNT]));
        }
        spans.extend(tracker.observe(sample(to), Pressure::Idle, &[]));
    }
    spans
}

fn duration_ms(spans: &[PrioritySpan]) -> u64 {
    spans.iter().map(|s| s.end_ms - s.start_ms).sum()
}

#[test]
fn the_same_service_costs_the_same_at_every_utc_phase() {
    for offset in [0, 249, 910, 999] {
        let runs = [(0, 120), (1_000, 1_120), (2_000, 2_120)];
        let spans = measure(offset, &runs);
        assert_eq!(duration_ms(&spans), 360);
        assert!(spans.iter().all(|s| {
            runs.iter()
                .any(|(start, end)| s.start_ms >= offset + start && s.end_ms <= offset + end)
        }));
        assert_eq!(duration_ms(&measure(offset, &[(0, 200)])), 200);
    }
}

#[test]
fn a_quiet_second_restarts_the_grace_period_for_unrelated_spikes() {
    assert_eq!(
        measure(970, &[(0, 149), (1_149, 1_250), (6_000, 6_110)]),
        []
    );
    assert_eq!(duration_ms(&measure(970, &[(0, 149), (1_148, 1_149)])), 150);
    let spans = measure(970, &[(0, 200), (1_200, 1_320)]);
    assert_eq!(duration_ms(&spans), 200);
}

#[test]
fn continuous_service_stays_compact_under_clock_read_jitter() {
    let mut tracker = Episodes::default();
    let start = Instant::now();
    let mut spans = Vec::new();
    for ms in (0..=3_500).step_by(5) {
        let at = Sample {
            monotonic: start + Duration::from_millis(ms),
            utc: Duration::from_millis(10_000 + ms + ms % 2),
        };
        let pressure = if ms == 3_500 {
            Pressure::Idle
        } else {
            Pressure::Saturated
        };
        spans.extend(tracker.observe(at, pressure, &[ACCOUNT]));
    }
    assert_eq!(duration_ms(&spans), 3_500);
    assert!(
        spans
            .windows(2)
            .all(|pair| pair[0].end_ms == pair[1].start_ms)
    );
    assert!(spans.len() <= 5);
}
