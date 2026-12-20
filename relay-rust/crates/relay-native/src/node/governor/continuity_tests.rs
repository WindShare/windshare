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
fn a_peer_refresh_mid_rotation_keeps_the_writer_in_priority() {
    use windshare_relay_access::entitlement::Entitlement;
    const INITIAL_SECONDS: u64 = 30;
    const REPORTED_SECONDS: u64 = 19;
    const FIRST_TURN_MS: u64 = 2_000;
    const REMOTE_REFRESH_MS: u64 = FIRST_TURN_MS + REPORTED_SECONDS * 1_000;
    const NEXT_TURN_MS: u64 = 22_000;
    const FRAME_BYTES: u64 = 65_536;
    let start = Instant::now();
    let mut state = paced(start, FRAME_BYTES / 2);
    let writers = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10].map(|id| writer(&mut state, id));
    let access = Service::default();
    let update = |id, version, seconds, now| {
        let snapshot = Entitlement {
            day: 0,
            version,
            valid_until: now + 300,
            remaining_bytes: 1_000_000_000,
            remaining_priority_seconds: seconds,
        };
        assert!(access.refresh(ISSUER, [id; 16], snapshot, now));
    };
    for id in 1..=10 {
        update(id, 1, INITIAL_SECONDS, START_MS / 1_000);
    }
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access.clone(), usage);
    let mut turns = Vec::new();
    let step = usize::try_from(TICK.as_millis()).unwrap();
    for ms in (0..=NEXT_TURN_MS).step_by(step) {
        let at = sample(start, ms);
        if ms == REMOTE_REFRESH_MS {
            // Another relay reported [2s, 21s) before the next local turn.
            update(1, 2, INITIAL_SECONDS - REPORTED_SECONDS, at.utc.as_secs());
        }
        governor.schedule_locked(&mut state, None, at, |state| {
            for w in &writers {
                state.offer(w.lane, std::iter::repeat(FRAME_BYTES), at.monotonic);
            }
        });
        for w in &writers {
            while let Some((lane, _)) = state.take(w.id()) {
                if lane == writers[0].lane {
                    turns.push(ms);
                }
            }
        }
    }
    assert_eq!(turns, [FIRST_TURN_MS, NEXT_TURN_MS]);
    let at = sample(start, NEXT_TURN_MS);
    let spans = state.checkpoint_priority(at);
    assert_eq!(
        spans
            .iter()
            .filter(|span| span.account == [1; 16])
            .map(|span| span.end_ms - span.start_ms)
            .sum::<u64>(),
        NEXT_TURN_MS - FIRST_TURN_MS
    );
    // A truncated refresh timestamp would lose the subsecond part of START_MS.
    // Spend all but 1ms of the actual remaining 10s, then the final millisecond.
    let mut start_ms = START_MS + NEXT_TURN_MS;
    let exhaustion_ms = START_MS + FIRST_TURN_MS + INITIAL_SECONDS * 1_000;
    for (end_ms, class) in [
        (exhaustion_ms - 1, Class::Priority),
        (exhaustion_ms, Class::Standard),
    ] {
        state.ledger.debit(
            PrioritySpan {
                account: [1; 16],
                start_ms,
                end_ms,
            },
            &mut Vec::new(),
        );
        state.refresh_classes_at(&access, Duration::from_millis(end_ms));
        assert_eq!(state.lane_class(writers[0].lane), class);
        start_ms = end_ms;
    }
}

#[test]
fn simultaneous_writers_keep_their_service_across_socket_completions() {
    check_writes(FRAME, FORWARD, 2_000, WRITE_US, TICK);
    check_writes(FRAME, REVERSE, 500, WRITE_US, TICK);
    check_writes(16 * 1024, REVERSE, 500, WRITE_US, TICK);
    check_writes(4 * FRAME, FORWARD, 500, WRITE_US, TICK);
}

#[test]
fn delayed_refills_keep_metering_while_writers_drain_the_credit() {
    // Both workloads sustain the cap, but the accumulated credit cannot fit
    // in the socket windows and takes many completions to spend.
    check_writes(FRAME, FORWARD, 600, 400, TICK * 4);
    check_writes(64 * 1024, REVERSE, 600, 2_000, TICK * 2);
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

fn service_intervals(mut spans: Vec<PrioritySpan>) -> Vec<PrioritySpan> {
    // Batch boundaries are incidental. Joining only adjacent spans keeps
    // duplicate charges visible even when a gap offsets them in the total.
    spans.sort_unstable();
    let mut coverage = Vec::new();
    for span in spans {
        assert!(span.start_ms < span.end_ms, "{span:?}");
        span.append(&mut coverage);
    }
    coverage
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

#[path = "equivalence_tests.rs"]
mod equivalence_tests;

#[path = "handoff_regression_tests.rs"]
mod handoff_regression_tests;
