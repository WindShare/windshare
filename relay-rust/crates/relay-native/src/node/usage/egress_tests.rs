use super::*;

const FULL_BPS: u64 = 200_000_000;
const FULL_BYTES: u64 = FULL_BPS * EGRESS_WINDOW_SECONDS / 8;

#[test]
fn captures_a_single_burst_as_well_as_continuous_load() {
    for steady in [false, true] {
        let mut sampler = Sampler::default();
        let mut now = Instant::now();
        let mut bytes = 0;
        sampler.observe(now, bytes);
        for i in 0..12 {
            now += WINDOW;
            if steady || i == 3 {
                bytes += FULL_BYTES;
            }
            sampler.observe(now, bytes);
        }
        assert_eq!(sampler.take(now), (Some(FULL_BPS), 12));
        assert_eq!(sampler.take(now), (None, 0));
        sampler.observe(now + WINDOW, bytes);
        assert_eq!(sampler.take(now + WINDOW), (Some(0), 1));
    }
}

#[test]
fn measures_actual_elapsed_time_and_rebases_after_stalls_and_resets() {
    let mut sampler = Sampler::default();
    let mut now = Instant::now();
    sampler.observe(now, 0);
    now += Duration::from_millis(5_500);
    sampler.observe(now, 55);
    assert_eq!(sampler.take(now), (Some(80), 1));
    now += WINDOW * 3;
    sampler.observe(now, FULL_BYTES);
    assert_eq!(sampler.take(now), (None, 0));
    now += WINDOW;
    sampler.observe(now, 0);
    assert_eq!(sampler.take(now), (None, 0));
    now += WINDOW;
    sampler.observe(now, 1);
    assert_eq!(sampler.take(now), (Some(2), 1));
    now += WINDOW;
    sampler.observe(now, u64::MAX);
    assert_eq!(sampler.take(now), (Some(u64::MAX), 1));
}

#[test]
fn backoff_bounds_memory_and_expires_old_bursts() {
    let mut sampler = Sampler::default();
    let mut now = Instant::now();
    sampler.observe(now, 0);
    for _ in 0..120 {
        now += WINDOW;
        sampler.observe(now, FULL_BYTES);
    }
    assert_eq!(sampler.take(now), (Some(0), 13));
    sampler.observe(now + WINDOW, FULL_BYTES * 2);
    assert_eq!(sampler.take(now + WINDOW + MAX_AGE), (None, 0));
}
