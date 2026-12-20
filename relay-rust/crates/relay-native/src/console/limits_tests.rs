use super::*;
use crate::console::database;
use rusqlite::Connection;
use std::net::Ipv4Addr;

fn spend(db: &mut Connection, ip: IpAddr, operation: Operation, now: u64) -> Option<ConsoleError> {
    let source = Source {
        address: Ok(ip),
        key: &[7; 32],
    };
    let tx = Management::begin(db, source, now).unwrap();
    let rejected = tx
        .throttle(operation, now)
        .err()
        .map(|e| e.downcast().unwrap());
    // A policy rejection is a normal committed response in the console.
    tx.commit().unwrap();
    rejected
}

#[test]
fn node_and_source_share_a_window_and_only_admitted_requests_consume_both() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let first = Ipv4Addr::new(192, 0, 2, 1);
    let second = "2001:db8:1::1".parse().unwrap();
    let start = 1_000;
    let end = start + WINDOW_MS;
    assert_eq!(spend(&mut db, second, Operation::Login, start), None);
    for _ in 0..8 {
        assert_eq!(
            spend(&mut db, first.into(), Operation::Login, start + 100),
            None
        );
    }
    for _ in 0..5 {
        assert_eq!(
            spend(
                &mut db,
                first.to_ipv6_mapped().into(),
                Operation::Login,
                end - 300
            ),
            Some(ConsoleError::too_many_requests("slow_down", 300))
        );
    }
    for _ in 0..3 {
        assert_eq!(spend(&mut db, second, Operation::Login, end - 200), None);
    }
    let third = "192.0.2.3".parse().unwrap();
    assert_eq!(
        spend(&mut db, third, Operation::Login, end - 1),
        Some(ConsoleError::too_many_requests("slow_down", 1))
    );
    // Rejected newcomers must not allocate any more rows after node saturation.
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 3);
    assert_eq!(
        spend(&mut db, first.into(), Operation::Enrollment, end - 1),
        None
    );
    assert_eq!(
        spend(&mut db, first.into(), Operation::PasswordChange, end - 1),
        None
    );
    assert_eq!(spend(&mut db, first.into(), Operation::Login, end), None);
    let stale: u32 = db
        .query_row(
            "SELECT count(*) FROM console_attempts WHERE expires <= ?1",
            [i64::try_from(end).unwrap()],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(stale, 0);
}

#[test]
fn enrollment_allows_a_shared_exit_burst_and_preserves_room_for_other_networks() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let office = "2001:db8:1::1".parse().unwrap();
    let colleague = "2001:db8:1::2".parse().unwrap();
    let other = "2001:db8:1:1::1".parse().unwrap();
    for _ in 0..48 {
        assert_eq!(spend(&mut db, office, Operation::Enrollment, 1), None);
    }
    assert_eq!(
        spend(&mut db, colleague, Operation::Enrollment, 2),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 1))
    );
    for _ in 0..12 {
        assert_eq!(spend(&mut db, other, Operation::Enrollment, 3), None);
    }
    assert_eq!(
        spend(&mut db, other, Operation::Enrollment, 4),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 3))
    );
}
