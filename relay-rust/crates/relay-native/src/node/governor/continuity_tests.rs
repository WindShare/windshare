use super::*;
use futures_util::FutureExt;
use std::collections::VecDeque;

const WRITE_US: u64 = 100;
const FORWARD: [usize; 4] = [0, 1, 2, 3];
const REVERSE: [usize; 4] = [3, 2, 1, 0];
const RATE: u64 = 125_000_000;
const FRAME: u64 = 15_625;

struct Writer {
    lane: u64,
    window: Arc<WriteWindow>,
    wake: Arc<Notify>,
    in_flight: VecDeque<(u64, WritePermit)>,
    completed: u64,
}

fn paced(start: Instant, rate: u64) -> State {
    let mut state = State::new();
    state.pacing.node.configure(Some(rate), start);
    state.pacing.node.charge(MAX_FRAME);
    state
}

fn writer(state: &mut State, id: u8) -> Writer {
    let window = Arc::default();
    let wake = Arc::default();
    let lane = state
        .register(
            Key([id; 12], [id; 16], 1),
            account(id),
            Class::Priority,
            Arc::clone(&wake),
            Arc::clone(&window),
        )
        .unwrap();
    Writer {
        lane,
        window,
        wake,
        in_flight: VecDeque::new(),
        completed: 0,
    }
}

impl Writer {
    fn id(&self) -> WriterId {
        WriterId::from(self.window.as_ref())
    }

    fn poll(&mut self, state: &mut State, at: Sample, us: u64, frame: u64, write_us: u64) {
        // The socket retains the permit through send(). Both slots may be
        // occupied before the actor sees the first completion.
        let writable = self.in_flight.front().is_some_and(|(due, _)| *due <= us);
        if writable {
            self.in_flight.pop_front();
            self.completed += frame;
        }
        if self.wake.notified().now_or_never().is_none() && !writable {
            return;
        }
        loop {
            state.offer(self.lane, std::iter::repeat(frame), at.monotonic);
            state.grant_pending(Some(self.id()), at.monotonic, Some((ISSUER, at)));
            let Some((_, permit)) = state.take(self.id()) else {
                break;
            };
            let due = self.in_flight.back().map_or(us, |entry| entry.0) + write_us;
            self.in_flight.push_back((due, permit));
        }
    }
}

#[test]
fn extending_a_queued_lane_grants_each_frame_once() {
    let now = Instant::now();
    let mut state = State::new();
    let w = writer(&mut state, 1);
    state.offer(w.lane, std::iter::once(FRAME), now);
    state.offer(w.lane, [FRAME, FRAME].into_iter(), now);
    state.grant_pending(None, now, None);

    assert!(state.take(w.id()).is_some());
    assert!(state.take(w.id()).is_some());
    assert!(state.active_lanes().is_empty());
}

#[test]
fn simultaneous_writers_keep_their_service_across_socket_completions() {
    check_writes(FRAME, FORWARD, 2_000, WRITE_US, TICK);
    check_writes(FRAME, REVERSE, 500, WRITE_US, TICK);
    check_writes(16 * 1024, REVERSE, 500, WRITE_US, TICK);
    check_writes(4 * FRAME, FORWARD, 500, WRITE_US, TICK);
}

#[test]
fn socket_completions_with_spare_bandwidth_cannot_extend_contention() {
    // At one frame per millisecond each, four writers can use only half the link.
    const DURATION_MS: u64 = 600;
    let (bytes, charged) = run_writes(FRAME, FORWARD, DURATION_MS, 1_000, TICK * 2);
    assert!(
        bytes
            .iter()
            .all(|&count| count >= FRAME * DURATION_MS * 9 / 10)
    );
    assert_eq!(charged, [0; 4]);
}

fn run_writes(
    frame: u64,
    order: [usize; 4],
    duration_ms: u64,
    write_us: u64,
    refill: Duration,
) -> ([u64; 4], [u64; 4]) {
    assert!(refill.as_micros().is_multiple_of(u128::from(write_us)));
    let start = Instant::now();
    let mut state = paced(start, RATE);
    let mut writers = [1, 2, 3, 4].map(|id| writer(&mut state, id));
    for writer in &writers {
        state.offer(writer.lane, std::iter::repeat(frame), start);
    }
    for us in (0..=duration_ms * 1_000).step_by(usize::try_from(write_us).unwrap()) {
        let elapsed = Duration::from_micros(us);
        let at = Sample {
            monotonic: start + elapsed,
            utc: Duration::from_millis(START_MS) + elapsed,
        };
        if elapsed.as_micros().is_multiple_of(refill.as_micros()) {
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        }
        for i in order {
            writers[i].poll(&mut state, at, us, frame, write_us);
        }
    }
    state.close_contention(sample(start, duration_ms));
    let mut charged = [0; 4];
    for span in state.pending_priority {
        charged[usize::from(span.account[0] - 1)] += span.end_ms - span.start_ms;
    }
    (writers.map(|w| w.completed), charged)
}

fn check_writes(frame: u64, order: [usize; 4], duration_ms: u64, write_us: u64, refill: Duration) {
    let (bytes, charged) = run_writes(frame, order, duration_ms, write_us, refill);
    // Never accept equal charges for writers that failed to saturate the link.
    assert!(
        bytes.iter().sum::<u64>() >= RATE * duration_ms / 1_000 * 99 / 100,
        "{bytes:?}"
    );
    let tick_ms = u64::try_from(TICK.as_millis()).unwrap();
    let edge_ms = tick_ms * 2;
    assert!(
        charged
            .iter()
            .all(|&ms| (duration_ms - edge_ms..=duration_ms).contains(&ms))
            && charged.iter().max().unwrap() - charged.iter().min().unwrap() <= tick_ms,
        "frame={frame} order={order:?} write_us={write_us} refill={refill:?} bytes={bytes:?} charged_ms={charged:?}"
    );
}

#[test]
fn a_claimed_permit_cannot_keep_a_blocked_writer_competing() {
    let start = Instant::now();
    let mut state = paced(start, 1_000_000);
    let blocked = writer(&mut state, 1);
    let moving = writer(&mut state, 2);
    let mut held = Vec::new();
    let mut forwarded = 0;
    for ms in (0..=300).step_by(5) {
        let at = sample(start, ms);
        for lane in [blocked.lane, moving.lane] {
            state.offer(lane, std::iter::repeat(5_000), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        while let Some((_, permit)) = state.take(blocked.id()) {
            held.push(permit);
        }
        while state.take(moving.id()).is_some() {
            forwarded += 1;
        }
    }
    state.close_contention(sample(start, 300));
    assert_eq!(held.len(), crate::config::SUBMITTED_DATA_FRAMES);
    assert!(forwarded > 50);
    assert_eq!(state.pending_priority, []);
}

#[test]
fn cancelling_the_only_competitor_cannot_charge_the_waiter() {
    let start = Instant::now();
    let mut state = paced(start, 100_000);
    let first = writer(&mut state, 1);
    let waiter = writer(&mut state, 2);
    state.offer(first.lane, std::iter::once(MAX_FRAME), start);
    state.offer(waiter.lane, std::iter::once(1_000), start);
    for ms in (0..=300).step_by(5) {
        let at = sample(start, ms);
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        assert!(state.take(first.id()).is_none());
        assert!(state.take(waiter.id()).is_none());
    }
    // LaneLease::drop schedules after removing the other principal.
    assert!(state.remove(first.lane));
    let at = sample(start, 300);
    state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
    assert!(state.take(waiter.id()).is_some());
    assert_eq!(state.pending_priority, []);
}

#[test]
fn resume_after_half_second_outage_does_not_qualify_a_short_transfer() {
    let start = Instant::now();
    let mut state = paced(start, 1_000_000);
    let writers = [1, 2].map(|id| writer(&mut state, id));
    // No scheduler observation, outstanding permit or socket write for 500 ms.
    for ms in (0..=40).step_by(5).chain([540]) {
        let at = sample(start, ms);
        for w in &writers {
            state.offer(w.lane, std::iter::repeat(20_000), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for w in &writers {
            while state.take(w.id()).is_some() {}
        }
    }
    state.close_contention(sample(start, 540));
    assert_eq!(state.pending_priority, []);
}

fn charge_ms(spans: &[PrioritySpan], account: u8) -> u64 {
    spans
        .iter()
        .filter(|s| s.account == [account; 16])
        .map(|s| s.end_ms - s.start_ms)
        .sum()
}

#[test]
fn one_frame_handoffs_are_independent_of_unrelated_polls() {
    const FRAME_BYTES: u64 = 10_000;
    const RATE: u64 = 1_000_000;
    const RUN_US: u64 = 2_000_000;
    const HANDOFF_US: u64 = 100;
    let run = |extra_poll: bool| {
        let start = Instant::now();
        let mut state = paced(start, RATE);
        let writers = [1, 2].map(|id| writer(&mut state, id));
        let at = |us| Sample {
            monotonic: start + Duration::from_micros(us),
            utc: Duration::from_millis(START_MS) + Duration::from_micros(us),
        };
        let mut grants = Vec::new();
        for w in &writers {
            state.offer(w.lane, std::iter::once(FRAME_BYTES), start);
        }
        let step = usize::try_from(TICK.as_micros()).unwrap();
        for us in (0..=RUN_US).step_by(step) {
            let now = at(us);
            state.grant_pending(None, now.monotonic, Some((ISSUER, now)));
            for w in &writers {
                if let Some((lane, permit)) = state.take(w.id()) {
                    grants.push((us, lane));
                    // The next head arrives at the same instant in both runs.
                    if extra_poll {
                        let midway = at(us + HANDOFF_US / 2);
                        state.grant_pending(None, midway.monotonic, Some((ISSUER, midway)));
                    }
                    drop(permit);
                    let next = at(us + HANDOFF_US);
                    state.offer(w.lane, std::iter::once(FRAME_BYTES), next.monotonic);
                    state.grant_pending(Some(w.id()), next.monotonic, Some((ISSUER, next)));
                }
            }
        }
        state.close_contention(at(RUN_US + HANDOFF_US));
        (
            grants,
            [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        )
    };
    let (grants, ordinary) = run(false);
    let (more_polls, observed) = run(true);
    assert_eq!(grants.len(), 200);
    assert_eq!(grants, more_polls);
    // Comparing two zero charges would also pass the skew check.
    assert!(
        ordinary
            .iter()
            .all(|&ms| ms >= RUN_US / 1_000 - 2 * FRAME_BYTES * 1_000 / RATE)
    );
    let max_skew = u64::try_from(TICK.as_millis()).unwrap();
    assert!(
        ordinary
            .into_iter()
            .zip(observed)
            .all(|(a, b)| a.abs_diff(b) <= max_skew),
        "same grants, ordinary_ms={ordinary:?}, extra_poll_ms={observed:?}"
    );
}

#[test]
fn a_stalled_node_cannot_qualify_two_short_transfers() {
    const STALL_MS: u64 = 120;
    const ACTIVE_MS: u64 = 40;
    let start = Instant::now();
    let mut state = paced(start, 1_000_000);
    let writers = [1, 2].map(|id| writer(&mut state, id));
    let step = usize::try_from(TICK.as_millis()).unwrap();
    for base in [0, ACTIVE_MS + STALL_MS] {
        for ms in (base..=base + ACTIVE_MS).step_by(step) {
            let at = sample(start, ms);
            for w in &writers {
                state.offer(w.lane, std::iter::repeat(20_000), at.monotonic);
            }
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            for w in &writers {
                while state.take(w.id()).is_some() {}
            }
        }
    }
    state.close_contention(sample(start, 2 * ACTIVE_MS + STALL_MS));
    assert_eq!(
        [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        [0, 0]
    );
}

#[test]
fn unclaimed_grants_do_not_establish_service() {
    const FRAME_BYTES: u64 = 65_536;
    const RUN_MS: u64 = 3_000;
    let start = Instant::now();
    let mut state = paced(start, 125_000);
    let writers = [1, 2].map(|id| writer(&mut state, id));
    for w in &writers {
        state.offer(w.lane, std::iter::repeat(FRAME_BYTES), start);
    }
    // The pump stays healthy. Neither actor hands any grant to its socket.
    for ms in (0..=RUN_MS).step_by(usize::try_from(TICK.as_millis()).unwrap()) {
        let at = sample(start, ms);
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
    }
    for w in &writers {
        state.remove(w.lane);
    }
    state.close_contention(sample(start, RUN_MS));
    assert_eq!(
        [1, 2].map(|id| charge_ms(&state.pending_priority, id)),
        [0, 0]
    );
}

#[test]
fn an_outage_before_the_first_turn_cannot_qualify_the_opening_wait() {
    let start = Instant::now();
    let mut state = paced(start, 1_000_000);
    let writers = [1, 2].map(|id| writer(&mut state, id));
    for w in &writers {
        state.offer(w.lane, std::iter::repeat(20_000), start);
    }
    for ms in [0, 200] {
        let at = sample(start, ms);
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for w in &writers {
            while state.take(w.id()).is_some() {}
        }
    }
    state.close_contention(sample(start, 200));
    assert_eq!(state.pending_priority, []);
}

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
    // Both actors wake before the next frame earns enough pacing credit.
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
            .all(|(&a, b)| a.min(b) >= RUN_MS - 3 * frame_ms && a.abs_diff(b) <= tick_ms),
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

#[test]
fn delayed_claims_on_a_full_writer_preserve_both_accounts_service() {
    const RATE: u64 = 1_000_000;
    const FRAME_BYTES: u64 = 5_000;
    const RUN_MS: u64 = 6_000;
    let tick = u64::try_from(TICK.as_millis()).unwrap();
    let run = |delay, socket| {
        let start = Instant::now();
        let mut state = paced(start, RATE);
        let mut writers = [1, 2].map(|id| writer(&mut state, id));
        for w in &writers {
            state.offer(w.lane, std::iter::repeat(FRAME_BYTES), start);
        }
        let mut due = [None; 2];
        for ms in 0..=RUN_MS {
            let at = sample(start, ms);
            if ms % tick == 0 {
                state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            }
            for (i, w) in writers.iter_mut().enumerate() {
                if w.wake.notified().now_or_never().is_some() {
                    due[i].get_or_insert(ms + [delay, 0][i]);
                }
                if due[i] == Some(ms) {
                    due[i] = None;
                    if socket {
                        w.wake.notify_one();
                    } else {
                        claim_backlogged(w, &mut state, at, FRAME_BYTES);
                    }
                }
                if socket {
                    w.poll(&mut state, at, ms * 1_000, FRAME_BYTES, 1_000);
                }
            }
        }
        state.close_contention(sample(start, RUN_MS));
        let submitted = writers.map(|w| w.completed + w.in_flight.len() as u64 * FRAME_BYTES);
        assert_eq!(submitted, [RUN_MS * RATE / 2_000; 2]);
        [1, 2].map(|id| charge_ms(&state.pending_priority, id))
    };
    for delay in [0, 3 * tick - 1, 3 * tick] {
        for socket in [false, true] {
            let billed = run(delay, socket);
            assert!(
                billed
                    .iter()
                    .all(|&ms| (RUN_MS - 6 * tick..=RUN_MS).contains(&ms)),
                "delay={delay} socket={socket} billed={billed:?}"
            );
        }
    }
}

#[test]
fn slow_link_pause_after_draining_never_bills_the_pause() {
    // Regression for Defect #1: on a slow link (640 ms/frame), a Priority flow
    // that drains its queue and pauses for 600 ms before resuming must never
    // be billed for the pause window — from either cold start or mid-burst.
    const RATE: u64 = 100_000;
    const FRAME_BYTES: u64 = 64_000;
    const FRAME_MS: u64 = FRAME_BYTES * 1_000 / RATE;
    const PAUSE_MS: u64 = 600;
    const END_MS: u64 = 2 * FRAME_MS + 100;
    const SMALL: u64 = 20_000;
    const BURST_STOP_OFFER_MS: u64 = 600;

    let start = Instant::now();
    let mut state = State::new();
    // Leave one full frame of cold-start credit so Priority drains immediately at t=0.
    state.pacing.node.configure(Some(RATE), start);
    let priority = writer(&mut state, 1);
    let std_window = Arc::<WriteWindow>::default();
    let std_lane = state
        .register(
            Key([2; 12], [2; 16], 1),
            account(2),
            Class::Standard,
            Arc::default(),
            Arc::clone(&std_window),
        )
        .unwrap();

    // Cold-start case: Priority offers a single frame at t=0, claims it, and pauses 600 ms.
    state.offer(priority.lane, std::iter::once(FRAME_BYTES), start);
    state.offer(std_lane, std::iter::repeat(FRAME_BYTES), start);
    state.grant_pending(None, start, Some((ISSUER, sample(start, 0))));
    assert!(state.take(priority.id()).is_some());
    assert!(state.take(WriterId::from(std_window.as_ref())).is_none());

    for ms in (5..=END_MS).step_by(5) {
        let at = sample(start, ms);
        state.offer(std_lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
        if ms >= PAUSE_MS {
            state.offer(priority.lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        while state.take(priority.id()).is_some() {}
        while state.take(WriterId::from(std_window.as_ref())).is_some() {}
    }
    state.close_contention(sample(start, END_MS));

    let pause_overlap: u64 = state
        .pending_priority
        .iter()
        .filter(|span| span.account == [1; 16])
        .map(|span| {
            span.end_ms
                .min(START_MS + PAUSE_MS)
                .saturating_sub(span.start_ms.max(START_MS))
        })
        .sum();
    assert_eq!(
        pause_overlap, 0,
        "charged pause time on slow link: {:?}",
        state.pending_priority
    );
    assert!(
        charge_ms(&state.pending_priority, 1) >= FRAME_MS,
        "resumed service did not meter: {:?}",
        state.pending_priority
    );

    // Mid-burst case: qualify Priority with fast frames, let its queue drain
    // completely, pause for a full 600 ms while Standard waits on a slow frame,
    // then resume and confirm both 0 ms billed during pause and continued billing after.
    let mut state = paced(start, RATE);
    let priority = writer(&mut state, 1);
    let std_window = Arc::<WriteWindow>::default();
    let std_lane = state
        .register(
            Key([2; 12], [2; 16], 1),
            account(2),
            Class::Standard,
            Arc::default(),
            Arc::clone(&std_window),
        )
        .unwrap();
    let mut drained_at = None;
    let mut final_end = BURST_STOP_OFFER_MS + 4_000;
    for ms in (0..=final_end).step_by(5) {
        let at = sample(start, ms);
        if ms < BURST_STOP_OFFER_MS {
            state.offer(priority.lane, std::iter::repeat(SMALL), at.monotonic);
            state.offer(std_lane, std::iter::repeat(SMALL), at.monotonic);
        } else if drained_at.is_none_or(|drained| ms < drained + PAUSE_MS) {
            state.offer(std_lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
        } else {
            state.offer(priority.lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
            state.offer(std_lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        while state.take(priority.id()).is_some() {}
        while state.take(WriterId::from(std_window.as_ref())).is_some() {}
        if ms >= BURST_STOP_OFFER_MS
            && drained_at.is_none()
            && !state.active_lanes().contains(&priority.lane)
        {
            drained_at = Some(ms);
            final_end = ms + PAUSE_MS + 3 * FRAME_MS;
        }
        if ms >= final_end {
            break;
        }
    }
    state.close_contention(sample(start, final_end));
    let drained = drained_at.expect("priority queue drained");
    let resume_at = drained + PAUSE_MS;
    let overlap = |from: u64, to: u64| -> u64 {
        state
            .pending_priority
            .iter()
            .filter(|span| span.account == [1; 16])
            .map(|span| {
                span.end_ms
                    .min(START_MS + to)
                    .saturating_sub(span.start_ms.max(START_MS + from))
            })
            .sum()
    };
    let pre_pause = overlap(0, drained);
    let mid_pause = overlap(drained + 5, resume_at);
    let post_pause = overlap(resume_at, final_end);
    assert!(
        pre_pause >= 150 && post_pause >= FRAME_MS,
        "pre_pause={pre_pause} post_pause={post_pause} drained={drained} spans={:?}",
        state.pending_priority
    );
    assert_eq!(
        mid_pause, 0,
        "charged mid-burst pause [{drained}..{resume_at}): {:?}",
        state.pending_priority
    );
}
