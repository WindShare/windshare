use super::*;
use alloc::vec;
const NOW: Duration = Duration::ZERO;
const S: Socket = Socket(1);
const EVENT: Event = Event::Refused(Refusal::Unavailable);
const BLOCK: usize = 16 << 10;

#[test]
fn disconnect_cancels_queued_space_and_late_completions_do_not_double_refund() {
    let mut traffic = Traffic::default();
    let mut pending = Vec::new();
    for id in 1..=MAX_QUEUED / SOCKET_QUEUE {
        let socket = Socket(u64::try_from(id).unwrap());
        for _ in 0..SOCKET_QUEUE / BLOCK {
            pending.push(traffic.queue(NOW, socket, EVENT, vec![0; BLOCK]).unwrap());
        }
        assert!(!traffic.available(NOW, socket, 1));
    }
    let next = Socket(1000);
    assert!(!traffic.available(NOW, next, 1));
    traffic.disconnect(S);
    assert!(traffic.available(NOW, next, BLOCK));
    for frame in pending {
        traffic.complete(frame);
    }
    assert_eq!(traffic.global.pending, 0);
}

#[test]
fn a_fast_writer_refunds_space_but_not_bandwidth() {
    let mut traffic = Traffic::default();
    for _ in 0..SOCKET_BYTES_PER_SECOND as usize / BLOCK {
        let frame = traffic.queue(NOW, S, EVENT, vec![0; BLOCK]).unwrap();
        traffic.complete(frame);
    }
    assert!(!traffic.available(NOW, S, BLOCK));
    assert!(traffic.available(NOW, Socket(2), BLOCK));
    assert!(traffic.available(SECOND, S, BLOCK));
}
