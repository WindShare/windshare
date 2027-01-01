use super::*;
use crate::AttemptId;
use core::net::Ipv4Addr;

const START: Duration = Duration::ZERO;
const SOURCE: SourceBucket = SourceBucket::V4(Ipv4Addr::LOCALHOST);
const OTHER: SourceBucket = SourceBucket::V4(Ipv4Addr::new(192, 0, 2, 1));

#[test]
fn saturation_neither_evicts_history_nor_charges_rejected_connections() {
    let mut pool = Pool::<Joins>::new(2, 1);
    pool.open(START, SOURCE).unwrap();
    assert_eq!(pool.open(START, SOURCE), Err(Denial::SourceCapacity));
    pool.open(START, OTHER).unwrap();
    assert_eq!(pool.open(START, SOURCE), Err(Denial::Capacity));
    pool.close(START, SOURCE);
    for _ in 1..48 {
        pool.open(START, SOURCE).unwrap();
        pool.close(START, SOURCE);
    }
    assert_eq!(pool.open(START, SOURCE), Err(Denial::SourceRate));
    pool.open(MINUTE, SOURCE).unwrap();
    assert_eq!(pool.active, 2);
    assert_eq!(pool.sources.len(), 2);
}

#[test]
fn source_history_has_a_hard_cap_and_cannot_displace_a_live_source() {
    let mut pool = Pool::<Joins>::receivers();
    pool.open(START, SOURCE).unwrap();
    for i in 1..MAX_SOURCES {
        let key = SourceBucket::V4(Ipv4Addr::from(u32::try_from(i).unwrap()));
        let now = Duration::from_millis(u64::try_from(i).unwrap() * 5);
        pool.open(now, key).unwrap();
        pool.close(now, key);
    }
    let now = Duration::from_secs(45);
    assert_eq!(pool.open(now, OTHER), Err(Denial::HistoryFull));
    pool.open(now, SOURCE).unwrap();
    pool.open(now + HISTORY, OTHER).unwrap();
    assert_eq!(pool.sources.len(), 2);
    assert_eq!(pool.sources[&SOURCE].active, 2);
}

#[test]
fn connection_and_registration_bursts_refill_independently_without_clock_reset() {
    let mut pool = Pool::<Registrations>::senders();
    let now = MINUTE;
    let keys = (0..=256).map(|i: u32| SourceBucket::V4(Ipv4Addr::from(i)));
    for (i, key) in keys.enumerate() {
        if i == 256 {
            assert_eq!(pool.open(now, key), Err(Denial::ConnectionRate));
            assert_eq!(pool.open(START, key), Err(Denial::ConnectionRate));
            pool.open(now + Duration::from_secs(1), key).unwrap();
            break;
        }
        pool.open(now, key).unwrap();
        assert_eq!(pool.register(now, key), i < 128);
        pool.close(now, key);
    }
}

#[test]
fn reconnecting_cannot_refill_registration_or_handshake_budgets() {
    let mut senders = Pool::<Registrations>::senders();
    let mut receivers = Pool::<Joins>::receivers();
    let slot = Slot::new(7).unwrap();
    let join = JoinCommand::Join(slot, &[1; 32]);
    let rejoin = JoinCommand::Rejoin(slot, AttemptId::new([1; 16]).unwrap());
    for i in 0..=24 {
        senders.open(START, SOURCE).unwrap();
        receivers.open(START, SOURCE).unwrap();
        assert_eq!(senders.register(START, SOURCE), i < 24);
        assert_eq!(receivers.check(START, SOURCE, join).is_ok(), i < 12);
        assert_eq!(receivers.check(START, SOURCE, rejoin).is_ok(), i < 24);
        receivers
            .check(START, SOURCE, JoinCommand::Prove(&[2; 32]))
            .unwrap();
        receivers.close(START, SOURCE);
        senders.close(START, SOURCE);
    }
    let now = Duration::from_secs(5);
    receivers.open(now, SOURCE).unwrap();
    receivers.check(now, SOURCE, join).unwrap();
    assert_eq!(
        receivers.check(now, SOURCE, join),
        Err(Refusal::RateLimited)
    );
}

#[test]
fn slot_history_slides_and_cooldown_counts_late_deadlines_by_event_time() {
    let mut joins = Joins::default();
    let check = |joins: &mut Joins, now, slot| {
        joins.check(now, JoinCommand::Join(Slot::new(slot).unwrap(), &[1; 32]))
    };
    for i in 0..6 {
        check(&mut joins, START, i).unwrap();
    }
    check(&mut joins, Duration::from_secs(59), 0).unwrap();
    assert_eq!(
        check(&mut joins, Duration::from_secs(59), 6),
        Err(Refusal::RateLimited)
    );
    check(&mut joins, MINUTE, 6).unwrap();
    let mut history = Interruptions::default();
    for seconds in [0, 61, 185, 122] {
        history.record(Duration::from_secs(seconds), SOURCE);
    }
    assert!(history.cooling(Duration::from_secs(1799), SOURCE));
    assert!(!history.cooling(Duration::from_secs(1799), OTHER));
    assert!(!history.cooling(Duration::from_mins(30), SOURCE));
}
