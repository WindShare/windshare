use super::*;

fn claim_backlogged(writer: &mut Writer, state: &mut State, at: Sample, frame: u64) {
    loop {
        state.offer(writer.lane, std::iter::repeat(frame), at.monotonic);
        state.grant_pending(Some(writer.id()), at.monotonic, Some((ISSUER, at)));
        let Some((_, permit)) = state.take(writer.id()) else {
            return;
        };
        drop(permit);
        writer.completed += frame;
    }
}

#[test]
fn actual_claims_still_count_after_one_pump_tick() {
    const FRAME_BYTES: u64 = 20_000;
    const RATE: u64 = 1_000_000;
    const DURATION_MS: u64 = 2_000;
    const WAKE_MS: [u64; 2] = [4, 6];
    let start = Instant::now();
    let mut state = paced(start, RATE);
    let mut writers = [1, 2].map(|id| writer(&mut state, id));
    for w in &writers {
        state.offer(w.lane, std::iter::repeat(FRAME_BYTES), start);
    }
    let mut wake_at = [None; 2];
    let tick_ms = u64::try_from(TICK.as_millis()).unwrap();
    let end = DURATION_MS + 2 * tick_ms;
    // Both actors wake well before the next frame has enough pacing credit.
    for ms in 0..=end {
        let at = sample(start, ms);
        if ms % tick_ms == 0 {
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        }
        for (i, w) in writers.iter_mut().enumerate() {
            if w.wake.notified().now_or_never().is_some() {
                wake_at[i].get_or_insert(ms + WAKE_MS[i]);
            }
            if wake_at[i] == Some(ms) {
                wake_at[i] = None;
                claim_backlogged(w, &mut state, at, FRAME_BYTES);
            }
        }
    }
    state.close_contention(sample(start, end));
    let bytes = writers.map(|w| w.completed);
    assert_eq!(bytes, [RATE * DURATION_MS / 1_000 / 2; 2]);
    let charged = [1, 2].map(|id| charge_ms(&state.pending_priority, id));
    let round_ms = 2 * FRAME_BYTES * 1_000 / RATE;
    assert!(
        charged.iter().all(|&ms| ms >= DURATION_MS - 2 * round_ms),
        "bytes={bytes:?} charged_ms={charged:?}"
    );
}

#[test]
fn polling_before_a_refill_at_the_same_instant_preserves_identical_turns() {
    const RATE: u64 = 1_000_000;
    const FRAME_BYTES: u64 = 10_000;
    const RUN_MS: u64 = 2_000;
    let tick_ms = u64::try_from(TICK.as_millis()).unwrap();
    let frame_ms = FRAME_BYTES * 1_000 / RATE;
    let run = |poll_first: bool| {
        let start = Instant::now();
        let mut state = paced(start, RATE);
        let writers = [1, 2].map(|id| writer(&mut state, id));
        for w in &writers {
            state.offer(w.lane, std::iter::once(FRAME_BYTES), start);
        }
        let mut granted = Vec::new();
        for ms in (0..=RUN_MS).step_by(usize::try_from(frame_ms).unwrap()) {
            let at = sample(start, ms);
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            let Some((w, (lane, permit))) = writers
                .iter()
                .find_map(|w| state.take(w.id()).map(|grant| (w, grant)))
            else {
                continue;
            };
            granted.push((ms, lane));
            // The timer and the next head arrive together. Neither event can
            // move the next grant forward because only half a frame fits.
            let next = sample(start, ms + tick_ms);
            if poll_first {
                state.grant_pending(None, next.monotonic, Some((ISSUER, next)));
            }
            drop(permit);
            state.offer(w.lane, std::iter::once(FRAME_BYTES), next.monotonic);
            state.grant_pending(Some(w.id()), next.monotonic, Some((ISSUER, next)));
            if !poll_first {
                state.grant_pending(None, next.monotonic, Some((ISSUER, next)));
            }
        }
        state.close_contention(sample(start, RUN_MS + tick_ms));
        (
            granted,
            [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        )
    };
    let (grants, actor_first) = run(false);
    let (same, timer_first) = run(true);
    assert_eq!(u64::try_from(grants.len()).unwrap() * frame_ms, RUN_MS);
    assert_eq!(grants, same);
    assert!(
        actor_first
            .iter()
            .zip(timer_first)
            .all(|(&a, b)| { a.min(b) >= RUN_MS - 2 * frame_ms && a.abs_diff(b) <= tick_ms }),
        "actor_first_ms={actor_first:?} timer_first_ms={timer_first:?}"
    );
}

#[test]
fn one_scheduler_outage_cannot_make_the_next_one_billable() {
    const ACTIVE_MS: u64 = 200;
    const OUTAGES_MS: [u64; 2] = [950, 900];
    const FRAME_BYTES: u64 = 20_000;
    let start = Instant::now();
    let mut state = paced(start, 1_000_000);
    let mut writers = [1, 2].map(|id| writer(&mut state, id));
    let first = ACTIVE_MS + OUTAGES_MS[0];
    let last = first + OUTAGES_MS[1];
    let step = usize::try_from(TICK.as_millis()).unwrap();
    // Each wake consumes its own grants immediately. There is no in-flight
    // write, claimed permit, or pump observation inside either outage.
    for ms in (0..=ACTIVE_MS).step_by(step).chain([first, last]) {
        let at = sample(start, ms);
        for w in &writers {
            state.offer(w.lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for w in &mut writers {
            while w.wake.notified().now_or_never().is_some() {
                claim_backlogged(w, &mut state, at, FRAME_BYTES);
            }
        }
    }
    state.close_contention(sample(start, last));
    let charged = [1, 2].map(|id| charge_ms(&state.pending_priority, id));
    let grace = u64::try_from(pacing::CATCH_UP_WINDOW.as_millis()).unwrap();
    assert!(
        charged.iter().all(|&ms| ms <= ACTIVE_MS + 2 * grace),
        "outages_ms={OUTAGES_MS:?} charged_ms={charged:?}"
    );
}

#[test]
fn late_pump_wakes_while_waiting_for_credit_keep_the_same_turns_and_charges() {
    const FRAME: u64 = 65_536;
    const RATE: u64 = FRAME / 2;
    const RUN_MS: u64 = 16_000;
    let run = |step: usize, skip: bool| {
        let start = Instant::now();
        let mut state = paced(start, RATE);
        let mut writers = [1, 2].map(|id| writer(&mut state, id));
        for writer in &writers {
            state.offer(writer.lane, std::iter::repeat(FRAME), start);
        }
        let mut turns = Vec::new();
        for ms in (0..=RUN_MS).step_by(step) {
            // Lose several polls inside a frame without delaying any grant.
            if skip && (1_005..1_040).contains(&(ms % 4_000)) {
                continue;
            }
            let at = sample(start, ms);
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            for w in &mut writers {
                while w.wake.notified().now_or_never().is_some() {
                    claim_backlogged(w, &mut state, at, FRAME);
                    turns.push((ms, w.lane, w.completed));
                }
            }
        }
        state.close_contention(sample(start, RUN_MS));
        (
            turns,
            [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        )
    };
    let nominal = usize::try_from(TICK.as_millis()).unwrap();
    let reference = run(nominal, false);
    assert_eq!(reference.0.len(), 8);
    assert!(reference.1.iter().all(|&ms| ms >= 12_000));
    for step in [32, 40, 50, 100] {
        let mut expected = reference.clone();
        let period = u64::try_from(step).unwrap();
        // A frame that becomes affordable between polls goes on the next wake.
        for (ms, _, _) in &mut expected.0 {
            *ms = ms.div_ceil(period) * period;
        }
        assert_eq!(run(step, false), expected, "wake interval {step} ms");
    }
    assert_eq!(run(nominal, true), reference);
}

#[test]
fn polls_before_a_frame_is_affordable_cannot_change_the_next_turn() {
    const FRAME: u64 = 10_000;
    const RATE: u64 = 100_000;
    const FRAME_MS: u64 = FRAME * 1_000 / RATE;
    const FRAMES: u64 = 10;
    const GAP_MS: u64 = 40;
    let run = |sparse: bool, delay: Duration| {
        let start = Instant::now();
        let mut state = paced(start, RATE);
        let mut writers = [1, 2].map(|id| writer(&mut state, id));
        for w in &writers {
            state.offer(w.lane, std::iter::repeat(FRAME), start);
        }
        let mut turns = Vec::new();
        let mut at = sample(start, 0);
        let step = usize::try_from(TICK.as_millis()).unwrap();
        for ms in (0..=FRAMES * FRAME_MS).step_by(step) {
            // No omitted poll has enough credit to move a grant forward.
            let phase = ms % FRAME_MS;
            if sparse && phase > FRAME_MS - GAP_MS {
                continue;
            }
            at = sample(start, ms);
            if ms != 0 && phase == 0 {
                at.monotonic += delay;
                at.utc += delay;
            }
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            for w in &mut writers {
                while w.wake.notified().now_or_never().is_some() {
                    claim_backlogged(w, &mut state, at, FRAME);
                    turns.push((at.utc, w.lane, w.completed));
                }
            }
        }
        state.close_contention(at);
        (
            turns,
            [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        )
    };
    for delay in [Duration::from_micros(1), Duration::from_millis(1), TICK] {
        let reference = run(false, delay);
        assert_eq!(reference.0.len() as u64, FRAMES);
        assert!(reference.1.iter().all(|&ms| ms >= (FRAMES - 2) * FRAME_MS));
        assert_eq!(run(true, delay), reference, "wake delay {delay:?}");
    }
}

#[test]
fn repeated_overdue_refills_cannot_establish_a_slow_rotation() {
    const FRAME: u64 = 20_000;
    const ACTIVE_MS: u64 = 200;
    let start = Instant::now();
    for gap in [31, 40, 100, 950] {
        let mut state = paced(start, 1_000_000);
        let mut writers = [1, 2].map(|id| writer(&mut state, id));
        let mut spans = Vec::new();
        let resume = ACTIVE_MS + 5 * gap;
        let end = resume + ACTIVE_MS;
        // Here credit would have paid for another frame inside every gap.
        for ms in (0..=ACTIVE_MS)
            .step_by(5)
            .chain((1..5).map(|i| ACTIVE_MS + i * gap))
            .chain((resume..=end).step_by(5))
        {
            let at = sample(start, ms);
            for w in &writers {
                state.offer(w.lane, std::iter::repeat(FRAME), at.monotonic);
            }
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            for w in &mut writers {
                while w.wake.notified().now_or_never().is_some() {
                    claim_backlogged(w, &mut state, at, FRAME);
                }
            }
            spans.extend(state.checkpoint_priority(at));
        }
        state.close_contention(sample(start, end));
        spans.extend(state.pending_priority);
        let grace = u64::try_from(TICK.as_millis()).unwrap();
        for id in [1, 2] {
            let overlap = |from: u64, to: u64| {
                spans
                    .iter()
                    .filter(|s| s.account == [id; 16])
                    .map(|s| {
                        s.end_ms
                            .min(START_MS + to)
                            .saturating_sub(s.start_ms.max(START_MS + from))
                    })
                    .sum::<u64>()
            };
            assert!(overlap(0, ACTIVE_MS) >= 150);
            assert!(overlap(resume, end) >= 150);
            for i in 0..5 {
                let from = ACTIVE_MS + i * gap;
                assert!(
                    overlap(from, from + gap) <= grace,
                    "gap {gap} ms, index {i}, account {id}"
                );
            }
        }
    }
}
