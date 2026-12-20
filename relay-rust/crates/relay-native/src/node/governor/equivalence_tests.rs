use super::*;

const RATE_BYTES_PER_MS: u64 = 1_000;
const RUN_MS: u64 = 1_200;
const WRITE_MS: u64 = 1;
const FRAME_BYTES: u64 = 5_000;
const ACCOUNT_IDS: [u8; 2] = [1, 2];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Timing {
    Ordinary,
    ReverseWakes,
    ReverseCompletions,
    ReportBeforeRefill,
    ReportBetweenWriters,
    ReportAfterWrites,
}

// Each refill funds a complete round. Both sockets drain before the next
// refill, so reversing completions cannot change who gets the next turn.
fn transfer(frame_bytes: u64, frames_per_writer: u64, timing: Timing) -> Vec<PrioritySpan> {
    let start = Instant::now();
    let mut state = paced(start, RATE_BYTES_PER_MS * 1_000);
    let mut writers = ACCOUNT_IDS.map(|id| writer(&mut state, id));
    let mut reports = Vec::new();
    for w in &writers {
        state.offer(w.lane, std::iter::repeat(frame_bytes), start);
    }
    state.grant_pending(None, start, Some((ISSUER, sample(start, 0))));

    let bytes_per_writer = frame_bytes * frames_per_writer;
    let round_ms = 2 * bytes_per_writer / RATE_BYTES_PER_MS;
    let order = |reverse| if timing == reverse { [1, 0] } else { [0, 1] };
    let poll = |w: &mut Writer, state: &mut State, ms| {
        w.poll(
            state,
            sample(start, ms),
            ms * 1_000,
            frame_bytes,
            WRITE_MS * 1_000,
        );
    };
    for round in 1..=RUN_MS / round_ms {
        let ms = round * round_ms;
        let at = sample(start, ms);
        if timing == Timing::ReportBeforeRefill {
            reports.extend(state.checkpoint_priority(at));
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for i in order(Timing::ReverseWakes) {
            poll(&mut writers[i], &mut state, ms);
            assert_eq!(writers[i].in_flight.len() as u64, frames_per_writer);
            if timing == Timing::ReportBetweenWriters && i == 0 {
                reports.extend(state.checkpoint_priority(at));
            }
        }
        for count in 1..=frames_per_writer {
            for i in order(Timing::ReverseCompletions) {
                poll(&mut writers[i], &mut state, ms + count * WRITE_MS);
            }
        }
        for w in &writers {
            assert!(w.in_flight.is_empty());
            assert_eq!(
                w.completed,
                round * bytes_per_writer,
                "timing={timing:?} at {ms}ms"
            );
        }
        if timing == Timing::ReportAfterWrites {
            reports.extend(
                state.checkpoint_priority(sample(start, ms + frames_per_writer * WRITE_MS)),
            );
        }
    }
    if matches!(
        timing,
        Timing::ReportBeforeRefill | Timing::ReportBetweenWriters | Timing::ReportAfterWrites
    ) {
        assert!(
            !reports.is_empty(),
            "no service published during {timing:?}"
        );
    }
    let end_ms = RUN_MS + frames_per_writer * WRITE_MS;
    state.close_contention(sample(start, end_ms));
    reports.extend(state.pending_priority);
    let coverage = service_intervals(reports);
    // The first partial round and the final socket drain are the only
    // uncertain edges. Every account must cover the entire interior once.
    assert_eq!(
        coverage.len(),
        ACCOUNT_IDS.len(),
        "{timing:?}: {coverage:?}"
    );
    for (span, id) in coverage.iter().zip(ACCOUNT_IDS) {
        assert_eq!(span.account, [id; 16]);
        assert!(
            (START_MS..=START_MS + round_ms).contains(&span.start_ms),
            "{span:?}"
        );
        assert!(
            (START_MS + RUN_MS..=START_MS + end_ms).contains(&span.end_ms),
            "{span:?}"
        );
    }
    coverage
}

#[test]
fn simultaneous_writes_are_independent_of_wakes_completions_and_reporting() {
    let reference = transfer(FRAME_BYTES, 2, Timing::Ordinary);
    for timing in [
        Timing::ReverseWakes,
        Timing::ReverseCompletions,
        Timing::ReportBeforeRefill,
        Timing::ReportBetweenWriters,
        Timing::ReportAfterWrites,
    ] {
        assert_eq!(transfer(FRAME_BYTES, 2, timing), reference, "{timing:?}");
    }
}

#[test]
fn equivalent_loads_keep_continuous_service_across_frames_and_rounds() {
    // Vary the refill interval at a fixed frame size, then change only the
    // packetization of the same two-frame byte budget.
    transfer(FRAME_BYTES, 1, Timing::Ordinary);
    transfer(FRAME_BYTES, 2, Timing::Ordinary);
    transfer(2 * FRAME_BYTES, 1, Timing::Ordinary);
}
