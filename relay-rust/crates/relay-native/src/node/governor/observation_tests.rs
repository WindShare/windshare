use super::*;

const ACCOUNT: AccountId = [1; 16];

#[test]
fn late_claims_cannot_charge_sleep_or_reopen_an_interrupted_turn() {
    let start = Instant::now();
    let at = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    let mut tracker = Episodes::new(TICK);
    let mut spans = Vec::new();
    // The first reservation was issued at 20 ms. A healthy pump cannot
    // turn the actor's delay in claiming it into priority service.
    for ms in (0..=300).step_by(5) {
        tracker.schedule(
            at(ms),
            Pressure::Saturated,
            &[ACCOUNT],
            &mut spans,
            PrioritySpan::append,
        );
    }
    assert!(tracker.claim(
        at(20).monotonic,
        Some(ACCOUNT),
        true,
        &mut spans,
        PrioritySpan::append
    ));
    tracker.checkpoint(at(300), &mut spans, PrioritySpan::append);
    assert_eq!(spans, []);
    // An older reservation is still queued in the writer, but the intervening
    // outage means it is no evidence of service in the new contest.
    tracker.schedule(
        at(400),
        Pressure::Saturated,
        &[ACCOUNT],
        &mut spans,
        PrioritySpan::append,
    );
    assert!(!tracker.claim(
        at(280).monotonic,
        Some(ACCOUNT),
        true,
        &mut spans,
        PrioritySpan::append
    ));
    for ms in (405..=700).step_by(5) {
        spans.extend(tracker.observe(at(ms), Pressure::Saturated, &[ACCOUNT]));
    }
    tracker.checkpoint(at(700), &mut spans, PrioritySpan::append);
    let grace = u64::try_from(TICK.as_millis()).unwrap();
    let total = spans.iter().map(|s| s.end_ms - s.start_ms).sum::<u64>();
    assert!((320..=320 + grace).contains(&total));
    assert!(spans.iter().all(|s| {
        s.end_ms <= 20 || (s.start_ms >= 300 && s.end_ms <= 300 + grace) || s.start_ms >= 400
    }));
}

#[test]
fn checkpoints_between_slow_public_turns_cannot_interrupt_service() {
    let start = Instant::now();
    let at = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    let mut tracker = Episodes::new(TICK);
    let mut spans = Vec::new();
    // Other public writers maintain the rotation while this account waits.
    for ms in (0..=3_500).step_by(100) {
        tracker.schedule(
            at(ms),
            Pressure::Saturated,
            &[ACCOUNT],
            &mut spans,
            PrioritySpan::append,
        );
        let winner = matches!(ms, 2_000 | 3_500).then_some(ACCOUNT);
        tracker.claim(
            at(ms).monotonic,
            winner,
            true,
            &mut spans,
            PrioritySpan::append,
        );
        tracker.checkpoint(at(ms + 50), &mut spans, PrioritySpan::append);
    }
    assert_eq!(spans.first().unwrap().start_ms, 2_000);
    assert_eq!(spans.last().unwrap().end_ms, 3_505);
}
