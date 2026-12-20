use super::*;
use futures_util::FutureExt;
use std::collections::VecDeque;

const WRITE_US: u64 = 100;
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

    fn poll(&mut self, state: &mut State, at: Sample, us: u64, frame: u64) {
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
            let due = self.in_flight.back().map_or(us, |entry| entry.0) + WRITE_US;
            self.in_flight.push_back((due, permit));
        }
    }
}

#[test]
fn simultaneous_writers_keep_their_service_across_socket_completions() {
    const FORWARD: [usize; 4] = [0, 1, 2, 3];
    const REVERSE: [usize; 4] = [3, 2, 1, 0];
    check_writes(FRAME, FORWARD, 2_000);
    check_writes(FRAME, REVERSE, 500);
    check_writes(16 * 1024, REVERSE, 500);
    check_writes(4 * FRAME, FORWARD, 500);
}

fn check_writes(frame: u64, order: [usize; 4], duration_ms: u64) {
    let start = Instant::now();
    let mut state = paced(start, RATE);
    let mut writers = [1, 2, 3, 4].map(|id| writer(&mut state, id));
    for writer in &writers {
        state.offer(writer.lane, std::iter::repeat(frame), start);
    }
    for us in (0..=duration_ms * 1_000).step_by(usize::try_from(WRITE_US).unwrap()) {
        let elapsed = Duration::from_micros(us);
        let at = Sample {
            monotonic: start + elapsed,
            utc: Duration::from_millis(START_MS) + elapsed,
        };
        if elapsed.as_micros().is_multiple_of(TICK.as_micros()) {
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        }
        for i in order {
            writers[i].poll(&mut state, at, us, frame);
        }
    }
    state.close_contention(sample(start, duration_ms));
    let mut charged = [0; 4];
    for span in state.pending_priority {
        charged[usize::from(span.account[0] - 1)] += span.end_ms - span.start_ms;
    }
    let bytes = writers.map(|w| w.completed);
    // Never accept equal charges for writers that failed to saturate the link.
    assert!(
        bytes.iter().sum::<u64>() >= RATE * duration_ms / 1_000 * 99 / 100,
        "{bytes:?}"
    );
    let edge_ms = u64::try_from((TICK * 2).as_millis()).unwrap();
    assert!(
        charged
            .iter()
            .all(|&ms| (duration_ms - edge_ms..=duration_ms).contains(&ms)),
        "frame={frame} order={order:?} bytes={bytes:?} charged_ms={charged:?}"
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
