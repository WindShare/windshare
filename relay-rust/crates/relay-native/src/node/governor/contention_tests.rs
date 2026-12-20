use super::*;

const ACCOUNT: AccountId = [1; 16];

impl Episodes {
    fn sample_grants(
        &mut self,
        at: Sample,
        pressure: Pressure,
        accounts: &[AccountId],
        grants: &[AccountId],
    ) -> Vec<PrioritySpan> {
        let mut spans = Vec::new();
        if pressure == Pressure::Idle && !grants.is_empty() {
            // A final claim may drain the public queue in the same instant.
            self.schedule(
                at,
                Pressure::Saturated,
                grants,
                &mut spans,
                PrioritySpan::append,
            );
        }
        if pressure != Pressure::Idle {
            self.schedule(at, pressure, accounts, &mut spans, PrioritySpan::append);
        }
        for id in grants {
            self.claim(
                at.monotonic,
                Some(*id),
                true,
                &mut spans,
                PrioritySpan::append,
            );
        }
        if pressure == Pressure::Idle {
            self.schedule(at, pressure, accounts, &mut spans, PrioritySpan::append);
        }
        spans
    }

    fn report(&mut self, at: Sample) -> Vec<PrioritySpan> {
        let mut spans = Vec::new();
        self.checkpoint(at, &mut spans, PrioritySpan::append);
        spans
    }
}

fn measure(origin_ms: u64, ranges: &[(u64, u64)]) -> Vec<PrioritySpan> {
    let start = Instant::now();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(origin_ms + ms),
    };
    let mut tracker = Episodes::new(TICK);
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
    let mut tracker = Episodes::new(TICK);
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

#[test]
fn fractional_service_is_independent_of_submillisecond_phase() {
    for phase in [0, 900] {
        let start = Instant::now();
        let sample = |us| Sample {
            monotonic: start + Duration::from_micros(us),
            utc: Duration::from_micros(phase + us),
        };
        let mut tracker = Episodes::new(TICK);
        let mut spans = Vec::new();
        for i in 0..1_000 {
            let at = i * 5_000;
            spans.extend(tracker.observe(sample(at), Pressure::Saturated, &[ACCOUNT]));
            spans.extend(tracker.observe(sample(at + 200), Pressure::Idle, &[]));
            if i < 749 {
                assert_eq!(spans, []);
            }
        }
        assert_eq!(duration_ms(&spans), 200);
        assert!(
            spans
                .windows(2)
                .all(|pair| pair[0].end_ms <= pair[1].start_ms)
        );
    }
}

#[test]
fn a_checkpoint_preserves_grace_and_publishes_a_busy_tail_exactly_once() {
    let start = Instant::now();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    let mut tracker = Episodes::new(TICK);
    let mut emitted = Vec::new();
    for ms in (0..600_000).step_by(25) {
        emitted.extend(tracker.sample_grants(
            sample(ms),
            Pressure::Saturated,
            &[ACCOUNT],
            &[ACCOUNT],
        ));
        if ms == 100 {
            assert_eq!(tracker.report(sample(ms)), []);
        }
    }
    emitted.extend(tracker.sample_grants(
        sample(600_000),
        Pressure::Saturated,
        &[ACCOUNT],
        &[ACCOUNT],
    ));
    emitted.extend(tracker.report(sample(600_000)));
    assert_eq!(duration_ms(&emitted), 600_000);
    assert_eq!(tracker.report(sample(600_000)), []);
    assert_eq!(
        duration_ms(&tracker.sample_grants(sample(600_005), Pressure::Idle, &[], &[])),
        5
    );
}

#[test]
fn a_prior_grant_cannot_pay_for_a_new_wait_during_the_quiet_period() {
    let start = Instant::now();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    let mut tracker = Episodes::new(TICK);
    let mut emitted = Vec::new();
    for ms in (0..200).step_by(5) {
        emitted.extend(tracker.sample_grants(
            sample(ms),
            Pressure::Saturated,
            &[ACCOUNT],
            &[ACCOUNT],
        ));
    }
    emitted.extend(tracker.sample_grants(sample(200), Pressure::Idle, &[], &[]));
    for ms in (250..500).step_by(5) {
        emitted.extend(tracker.sample_grants(sample(ms), Pressure::Saturated, &[ACCOUNT], &[]));
    }
    emitted.extend(tracker.report(sample(500)));
    assert_eq!(duration_ms(&emitted), 200);
}

#[test]
fn reporting_during_refill_cannot_change_qualification() {
    let start = Instant::now();
    let sample = |us| Sample {
        monotonic: start + Duration::from_micros(us),
        utc: Duration::from_micros(us),
    };
    for checkpoint in [false, true] {
        let mut tracker = Episodes::new(TICK);
        let mut spans = Vec::new();
        for n in 0..30 {
            let us = n * 20_000;
            spans.extend(tracker.sample_grants(sample(us), Pressure::Saturated, &[ACCOUNT], &[]));
            if checkpoint && n == 29 {
                spans.extend(tracker.report(sample(us + 4_900)));
            }
            spans.extend(tracker.sample_grants(
                sample(us + 5_000),
                Pressure::Idle,
                &[],
                &[ACCOUNT],
            ));
        }
        assert_eq!(duration_ms(&spans), 150);
    }
}

#[test]
fn an_isolated_grant_followed_by_queueing_does_not_qualify() {
    let start = Instant::now();
    let mut tracker = Episodes::new(TICK);
    let mut spans = Vec::new();
    for ms in (0..=2_000).step_by(5) {
        let at = Sample {
            monotonic: start + Duration::from_millis(ms),
            utc: Duration::from_millis(ms),
        };
        let grants: &[AccountId] = if ms == 0 { &[ACCOUNT] } else { &[] };
        spans.extend(tracker.sample_grants(at, Pressure::Saturated, &[ACCOUNT], grants));
    }
    spans.extend(tracker.report(Sample {
        monotonic: start + Duration::from_secs(2),
        utc: Duration::from_secs(2),
    }));
    assert_eq!(spans, []);
}

#[test]
fn a_stalled_scheduler_cannot_bridge_to_a_later_rotation() {
    let start = Instant::now();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    let mut tracker = Episodes::new(TICK);
    let mut spans = Vec::new();
    for ms in (0..=200).step_by(5) {
        spans.extend(tracker.observe(sample(ms), Pressure::Saturated, &[ACCOUNT]));
    }
    // Another account is the first to make progress after resuming.
    tracker.schedule(
        sample(30_000),
        Pressure::Saturated,
        &[ACCOUNT],
        &mut spans,
        PrioritySpan::append,
    );
    tracker.claim(
        sample(30_000).monotonic,
        None,
        true,
        &mut spans,
        PrioritySpan::append,
    );
    for ms in (30_005..=30_205).step_by(5) {
        spans.extend(tracker.observe(sample(ms), Pressure::Saturated, &[ACCOUNT]));
    }
    spans.extend(tracker.report(sample(30_205)));
    assert!(
        spans
            .iter()
            .all(|span| span.end_ms <= 205 || span.start_ms >= 30_000)
    );
    assert!((400..=410).contains(&duration_ms(&spans)));
}

#[test]
fn first_grant_after_others_turns_cannot_retroactively_charge_the_queue() {
    const PUMP_MS: usize = 100;
    let start = Instant::now();
    let mut tracker = Episodes::new(Duration::from_millis(PUMP_MS as u64));
    let mut spans = Vec::new();
    let mut debit_ms = 0;
    let at = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    for ms in (0..=3_500).step_by(PUMP_MS) {
        let served: &[AccountId] = if ms == 2_000 || ms == 3_500 {
            &[ACCOUNT]
        } else {
            &[]
        };
        let mut debit = |span: PrioritySpan, output: &mut Vec<PrioritySpan>| {
            debit_ms += span.end_ms - span.start_ms;
            span.append(output);
        };
        tracker.schedule(
            at(ms),
            Pressure::Saturated,
            &[ACCOUNT],
            &mut spans,
            &mut debit,
        );
        tracker.claim(
            at(ms).monotonic,
            served.first().copied(),
            true,
            &mut spans,
            &mut debit,
        );
        if ms == 3_200 {
            tracker.checkpoint(at(ms), &mut spans, debit);
            assert_eq!(debit_ms, 0);
            assert_eq!(spans, []);
        }
    }
    spans.extend(tracker.report(at(3_500)));
    assert_eq!(debit_ms, 1_500);
    assert_eq!(duration_ms(&spans), debit_ms);
    assert_eq!(spans[0].start_ms, 2_000);
}

#[test]
fn consecutive_slow_grants_need_evidence_of_sustained_service() {
    const PUMP_MS: usize = 100;
    let start = Instant::now();
    let mut tracker = Episodes::new(Duration::from_millis(PUMP_MS as u64));
    let mut spans = Vec::new();
    let at = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(ms),
    };
    for ms in (0..=4_000).step_by(PUMP_MS) {
        let grants: &[AccountId] = if ms % 2_000 == 0 { &[ACCOUNT] } else { &[] };
        spans.extend(tracker.sample_grants(at(ms), Pressure::Saturated, &[ACCOUNT], grants));
        if ms == 2_500 {
            spans.extend(tracker.report(at(ms)));
            assert_eq!(spans, []);
        }
    }
    spans.extend(tracker.report(at(4_000)));
    assert_eq!(duration_ms(&spans), 4_000);
}

#[test]
fn joining_and_returning_accounts_only_pay_for_their_own_turns() {
    let start = Instant::now();
    let [a, b, c, d] = [1, 2, 3, 4].map(|id| [id; 16]);
    let mut episodes = Episodes::new(TICK);
    let mut charged = [0; 4];
    for ms in (0..=600).step_by(5) {
        let at = Sample {
            monotonic: start + Duration::from_millis(ms),
            utc: Duration::from_millis(ms),
        };
        let contenders: &[AccountId] = match ms {
            0..200 => &[b, d],
            200..400 => &[a, b, c],
            400..600 => &[c, d],
            _ => &[],
        };
        for span in episodes.observe(at, Pressure::Saturated, contenders) {
            charged[usize::from(span.account[0] - 1)] += span.end_ms - span.start_ms;
            if span.account == d {
                assert!(span.end_ms <= 200 || span.start_ms >= 400);
            }
        }
    }
    assert_eq!(charged, [200, 400, 400, 400]);
}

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
    assert_eq!(tracker.report(at(300)), []);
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
    spans.extend(tracker.report(at(700)));
    let grace = u64::try_from(TICK.as_millis()).unwrap();
    assert!((320..=320 + grace).contains(&duration_ms(&spans)));
    assert!(spans.iter().all(|s| {
        s.end_ms <= 20 || (s.start_ms >= 300 && s.end_ms <= 300 + grace) || s.start_ms >= 400
    }));
}
