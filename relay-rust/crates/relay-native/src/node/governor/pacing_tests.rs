use super::{CATCH_UP_WINDOW, MAX_FRAME, Pacing, PublicPacing};
use std::time::Duration;
use tokio::time::Instant;

const EXAMPLE_RATE: u64 = 12_500_000;

#[test]
fn a_backlogged_flow_keeps_its_configured_rate_across_delayed_wakes() {
    for rate in [EXAMPLE_RATE, EXAMPLE_RATE * 2] {
        let now = Instant::now();
        let mut pacing = Pacing::default();
        assert!(pacing.configure(Some(rate), now));
        assert_eq!(pacing.replenish(now), MAX_FRAME);
        pacing.charge(MAX_FRAME);

        let mut elapsed_ms = 0;
        let mut forwarded = 0;
        for delay_ms in [5, 5, 16, 20].into_iter().cycle().take(100) {
            elapsed_ms += delay_ms;
            let available = pacing.replenish(now + Duration::from_millis(elapsed_ms));
            let whole_frames = available / MAX_FRAME * MAX_FRAME;
            pacing.charge(whole_frames);
            forwarded += whole_frames;
        }
        let earned = rate * elapsed_ms / 1_000;
        assert_eq!(forwarded, earned / MAX_FRAME * MAX_FRAME);
    }
}

#[test]
fn idle_credit_is_bounded_even_at_the_largest_rate() {
    let rate = u64::MAX;
    let mut pacing = Pacing::default();
    let now = Instant::now();
    pacing.configure(Some(rate), now);
    let idle = now + Duration::from_secs(60);
    let catch_up =
        u128::from(rate) * CATCH_UP_WINDOW.as_nanos() / Duration::from_secs(1).as_nanos();
    let limit = MAX_FRAME + u64::try_from(catch_up).unwrap();

    assert_eq!(pacing.replenish(idle), limit);
    pacing.charge(limit);
    assert_eq!(pacing.replenish(idle), 0);
}

#[test]
fn fractional_credit_survives_wakes_and_charges() {
    let now = Instant::now();
    let mut pacing = Pacing::default();
    pacing.configure(Some(3), now);
    pacing.charge(MAX_FRAME);

    assert_eq!(pacing.replenish(now + Duration::from_millis(200)), 0);
    assert_eq!(pacing.replenish(now + Duration::from_millis(400)), 1);
    pacing.charge(1);
    assert_eq!(pacing.replenish(now + Duration::from_secs(1)), 2);
}

#[test]
fn rate_changes_clamp_credit_and_unchanged_settings_preserve_it() {
    let mut pacing = Pacing::default();
    let now = Instant::now();
    assert!(pacing.configure(Some(EXAMPLE_RATE * 2), now));
    let idle = now + Duration::from_secs(1);
    let available = pacing.replenish(idle);
    assert!(available > MAX_FRAME);
    assert!(!pacing.configure(Some(EXAMPLE_RATE * 2), idle));
    assert_eq!(pacing.replenish(idle), available);

    assert!(pacing.configure(Some(EXAMPLE_RATE), idle));
    assert_eq!(pacing.replenish(idle), MAX_FRAME);
    assert!(pacing.configure(None, idle));
    assert_eq!(pacing.replenish(idle), u64::MAX);
    pacing.charge(u64::MAX);
    assert_eq!(pacing.replenish(idle), u64::MAX);
    assert!(pacing.configure(Some(EXAMPLE_RATE), idle));
    assert_eq!(pacing.replenish(idle), MAX_FRAME);
}

#[test]
fn public_ceiling_limits_only_public_frames_with_or_without_node_capacity() {
    use super::Bandwidth;
    use windshare_relay_access::{
        Principal,
        entitlement::Class,
        governor::{Demand, Scheduler},
    };

    for node_rate in [None, Some(MAX_FRAME * 4)] {
        let now = Instant::now();
        let mut pacing = Bandwidth::default();
        pacing.node.configure(node_rate, now);
        pacing.public.configure(Some(MAX_FRAME), now);
        let mut scheduler = Scheduler::new(4, MAX_FRAME);
        let head = |principal, class, bytes| Demand {
            principal: Principal::Local([principal; 16]),
            class,
            bytes,
        };
        let mut serve = |scheduler: &mut Scheduler<u8>, now| {
            let initial = pacing.replenish(now);
            let mut remaining = initial;
            let grant = scheduler.next(|class, bytes| remaining.reserve(class, bytes));
            pacing.charge(&initial, &remaining);
            grant
        };
        assert!(scheduler.request(1, head(1, Class::Standard, MAX_FRAME)));
        assert_eq!(serve(&mut scheduler, now), Some((1, MAX_FRAME)));
        assert!(scheduler.request(1, head(1, Class::Standard, MAX_FRAME)));
        assert_eq!(serve(&mut scheduler, now), None);
        assert!(scheduler.request(2, head(2, Class::Owner, MAX_FRAME / 2)));
        assert_eq!(serve(&mut scheduler, now), Some((2, MAX_FRAME / 2)));
        let later = now + Duration::from_millis(250);
        assert_eq!(serve(&mut scheduler, later), None);
        assert_eq!(
            serve(&mut scheduler, now + Duration::from_secs(1)),
            Some((1, MAX_FRAME))
        );
    }
}

#[test]
fn preemption_engage_starts_without_burst_credit_and_still_admits_max_frame() {
    let now = Instant::now();

    // Uncapped None -> Some backoff starts at zero credit but keeps burst_limit >= MAX_FRAME.
    let mut uncapped = Pacing::default();
    assert!(uncapped.apply_preemption(PublicPacing::Engage(8_192), now));
    assert_eq!(uncapped.replenish(now), 0);
    assert!(uncapped.replenish(now + Duration::from_secs(9)) >= MAX_FRAME);

    // An unbinding static cap with full burst credit also resets to zero on backoff entry.
    let mut capped = Pacing::default();
    assert!(capped.configure(Some(6_250_000), now));
    let idle = now + Duration::from_secs(1);
    assert!(capped.replenish(idle) > MAX_FRAME);
    assert!(capped.apply_preemption(PublicPacing::Engage(300_000), idle));
    assert_eq!(capped.replenish(idle), 0);

    // Re-applying the same rate is a no-op and preserves earned credit.
    let after_100ms = idle + Duration::from_millis(100);
    assert!(!capped.apply_preemption(PublicPacing::Engage(300_000), after_100ms));
    assert_eq!(capped.replenish(after_100ms), 30_000);
}

#[test]
fn preemption_adjust_settles_prior_credit_and_avoids_large_frame_starvation() {
    let now = Instant::now();

    // High-rate tick credit earned before a 250 ms rate tweak is settled instead of dropped.
    let mut high_rate = Pacing::default();
    assert!(high_rate.apply_preemption(PublicPacing::Engage(100_000_000), now));
    let tick = now + Duration::from_millis(5);
    assert!(high_rate.apply_preemption(PublicPacing::Adjust(99_000_000), tick));
    assert_eq!(high_rate.replenish(tick), 500_000);

    // Repeated 250 ms adjustments below MAX_FRAME * 4 B/s accumulate credit until MAX_FRAME fits,
    // remaining bounded by the bucket's burst_limit.
    let mut tracked = Pacing::default();
    assert!(tracked.apply_preemption(PublicPacing::Engage(100_000), now));
    let t1 = now + Duration::from_millis(250);
    assert!(tracked.apply_preemption(PublicPacing::Adjust(104_000), t1));
    assert_eq!(tracked.replenish(t1), 25_000);
    let t2 = t1 + Duration::from_millis(250);
    assert!(tracked.apply_preemption(PublicPacing::Adjust(100_000), t2));
    assert_eq!(tracked.replenish(t2), 51_000);
    let t3 = t2 + Duration::from_millis(250);
    assert!(tracked.apply_preemption(PublicPacing::Adjust(104_000), t3));
    let available = tracked.replenish(t3);
    assert_eq!(available, MAX_FRAME + 2_500);
    tracked.charge(MAX_FRAME);
    assert_eq!(tracked.replenish(t3), 2_500);
}

#[test]
fn bandwidth_paced_matches_credit_paced_across_caps_and_classes() {
    use super::Bandwidth;
    use windshare_relay_access::entitlement::Class;

    let now = Instant::now();
    for (node_cap, public_cap, expect_public_paced) in [
        (None, None, false),
        (Some(EXAMPLE_RATE), None, true),
        (None, Some(EXAMPLE_RATE), true),
        (Some(EXAMPLE_RATE), Some(EXAMPLE_RATE / 2), true),
    ] {
        let mut bandwidth = Bandwidth::default();
        bandwidth.node.configure(node_cap, now);
        bandwidth.public.configure(public_cap, now);
        let credit = bandwidth.replenish(now);
        for class in [
            Class::Owner,
            Class::Priority,
            Class::Standard,
            Class::Lowest,
        ] {
            let expected = expect_public_paced && class != Class::Owner;
            assert_eq!(bandwidth.paced(class), expected);
            assert_eq!(credit.paced(class), expected);
        }
    }
}

#[test]
fn disabled_preemption_preserves_static_public_cap_and_updates_on_reconfigure() {
    use super::{Bandwidth, preemption::Egress};

    let now = Instant::now();
    for (node_cap, public_cap, expected_cap) in [
        (Some(10_000_000), None, Some(10_000_000)),
        (None, Some(5_000_000), Some(5_000_000)),
        (Some(10_000_000), Some(5_000_000), Some(5_000_000)),
    ] {
        let mut bandwidth = Bandwidth::default();
        let change = bandwidth.configure(node_cap, public_cap, Some(20_000_000), false, now);
        assert!(change.changed);
        assert!(change.governed);
        assert!(!change.preempting);
        assert_eq!(change.preemption_mode, "disabled");
        assert_eq!(bandwidth.public.capacity(), expected_cap);

        let wire = Egress::default();
        wire.record(true, 1_000_000);
        wire.record(false, 1_000_000);
        assert_eq!(bandwidth.observe_wire(&wire, now), None);
        assert_eq!(
            bandwidth.observe_wire(&wire, now + Duration::from_millis(250)),
            None
        );
        assert_eq!(bandwidth.public.capacity(), expected_cap);

        // Changing static cap while preemption stays disabled updates public pacing directly.
        let lowered = expected_cap.map(|rate| rate / 2);
        let updated = bandwidth.configure(
            node_cap.map(|_| lowered.unwrap()),
            lowered,
            None,
            false,
            now,
        );
        assert!(updated.changed);
        assert!(!updated.preempting);
        assert_eq!(updated.preemption_mode, "disabled");
        assert_eq!(bandwidth.public.capacity(), lowered);
        assert_eq!(
            bandwidth.observe_wire(&wire, now + Duration::from_millis(500)),
            None
        );
        assert_eq!(bandwidth.public.capacity(), lowered);
    }
}

#[test]
fn unrelated_reconfigure_preserves_active_preemption_and_disabling_restores_static_cap() {
    use super::{Bandwidth, preemption::Egress};

    for static_cap in [Some(10_000_000), None] {
        let start = Instant::now();
        let mut bandwidth = Bandwidth::default();
        let initial = bandwidth.configure(static_cap, None, None, true, start);
        assert!(initial.changed && initial.governed && initial.preempting);
        assert_eq!(initial.preemption_mode, "adaptive");
        assert_eq!(bandwidth.public.capacity(), static_cap);

        let wire = Egress::default();
        assert_eq!(bandwidth.observe_wire(&wire, start), None);
        wire.record(true, 500_000);
        wire.record(false, 2_500_000);
        let probe_at = start + Duration::from_millis(250);
        assert!(bandwidth.observe_wire(&wire, probe_at).is_some());
        assert_eq!(bandwidth.public.capacity(), Some(5_000_000));

        // Unrelated reload with unchanged capacity/policy must not clobber the active backoff.
        let unchanged = bandwidth.configure(static_cap, None, None, true, probe_at);
        assert!(!unchanged.changed);
        assert_eq!(bandwidth.public.capacity(), Some(5_000_000));

        // Disabling preemption immediately restores the static ceiling and keeps it intact.
        let disabled = bandwidth.configure(static_cap, None, None, false, probe_at);
        assert!(disabled.changed && !disabled.preempting);
        assert_eq!(disabled.governed, static_cap.is_some());
        assert_eq!(disabled.preemption_mode, "disabled");
        assert_eq!(bandwidth.public.capacity(), static_cap);
        assert_eq!(
            bandwidth.observe_wire(&wire, probe_at + Duration::from_millis(250)),
            None
        );
        assert_eq!(bandwidth.public.capacity(), static_cap);
    }
}

#[test]
fn credit_wait_tracks_the_later_of_both_buckets_including_fractional_bytes() {
    const FRAME: u64 = 100;
    let start = Instant::now();
    // With no public credit the public cap binds. With a head start the
    // faster node bucket can still be the last one to admit the frame.
    for (head_start, due_ms) in [(0, 1_000), (80, 500)] {
        let mut pacing = super::Bandwidth::default();
        pacing.configure(Some(200), Some(100), None, false, start);
        pacing.node.charge(MAX_FRAME);
        pacing.public.charge(MAX_FRAME - head_start);
        let elapsed = Duration::from_micros(1_500);
        pacing.replenish(start + elapsed);
        let wait = pacing.credit_wait(FRAME);
        let remaining = Duration::from_millis(due_ms).checked_sub(elapsed).unwrap();
        assert!(wait.covers(remaining));
        assert!(!wait.covers(remaining + Duration::from_nanos(1)));
    }
}
