use super::*;
use crate::console::database;
use rusqlite::Connection;
use std::net::Ipv4Addr;

fn spend_source(
    db: &mut Connection,
    source: &ClientSource,
    operation: Operation,
    now: u64,
) -> Option<ConsoleError> {
    let tx = database::Management::begin(db, now).unwrap();
    let limiter = Limiter {
        source,
        key: &[7; 32],
    };
    let rejected = limiter
        .throttle(&tx.db, operation, tx.now())
        .err()
        .map(|e| e.downcast().unwrap());
    // A policy rejection is a normal committed response in the console.
    tx.commit().unwrap();
    rejected
}

fn spend(db: &mut Connection, ip: IpAddr, operation: Operation, now: u64) -> Option<ConsoleError> {
    spend_source(db, &ClientSource::Resolved(ip), operation, now)
}

#[test]
fn node_and_source_share_a_window_and_only_admitted_requests_consume_both() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let sources: [IpAddr; 4] = [
        Ipv4Addr::new(192, 0, 2, 1).into(),
        "2001:db8:1::1".parse().unwrap(),
        Ipv4Addr::new(192, 0, 2, 2).into(),
        "2001:db8:2::1".parse().unwrap(),
    ];
    let first_v4 = Ipv4Addr::new(192, 0, 2, 1);
    let start = 1_000;
    let end = start + WINDOW_MS;
    for _ in 0..12 {
        assert_eq!(spend(&mut db, sources[0], Operation::Login, start), None);
    }
    for _ in 0..5 {
        assert_eq!(
            spend(
                &mut db,
                first_v4.to_ipv6_mapped().into(),
                Operation::Login,
                end - 300
            ),
            Some(ConsoleError::too_many_requests("slow_down", 300))
        );
    }
    // Dual-stack or multiple distinct sources each get their own 12/min allowance up to 48/min.
    for &source in &sources[1..] {
        for _ in 0..12 {
            assert_eq!(spend(&mut db, source, Operation::Login, end - 200), None);
        }
    }
    let fifth: IpAddr = "192.0.2.9".parse().unwrap();
    assert_eq!(
        spend(&mut db, fifth, Operation::Login, end - 1),
        Some(ConsoleError::too_many_requests("slow_down", 1))
    );
    // Rejected newcomers must not allocate any more rows after node saturation.
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 5);
    assert_eq!(
        spend(&mut db, sources[0], Operation::Enrollment, end - 1),
        None
    );
    assert_eq!(
        spend(&mut db, sources[0], Operation::PasswordChange, end - 1),
        None
    );
    assert_eq!(spend(&mut db, sources[0], Operation::Login, end), None);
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
    let office: IpAddr = "2001:db8:1::1".parse().unwrap();
    let colleague: IpAddr = "2001:db8:1::2".parse().unwrap();
    let other_networks: [IpAddr; 3] = [
        "2001:db8:1:1::1".parse().unwrap(),
        "2001:db8:1:2::1".parse().unwrap(),
        "2001:db8:1:3::1".parse().unwrap(),
    ];
    for _ in 0..30 {
        assert_eq!(spend(&mut db, office, Operation::Enrollment, 1), None);
    }
    assert_eq!(
        spend(&mut db, colleague, Operation::Enrollment, 2),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 1))
    );
    for network in other_networks {
        for _ in 0..30 {
            assert_eq!(spend(&mut db, network, Operation::Enrollment, 3), None);
        }
    }
    let fifth: IpAddr = "2001:db8:1:4::1".parse().unwrap();
    assert_eq!(
        spend(&mut db, fifth, Operation::Enrollment, 4),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 3))
    );
}

#[test]
fn invalid_proxy_header_refuses_source_limited_operations_without_affecting_password_change() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let bad = ClientSource::InvalidProxyHeader {
        peer: Ipv4Addr::LOCALHOST.into(),
        reason: "trusted proxy source IP missing".into(),
    };
    for operation in [Operation::Login, Operation::Enrollment] {
        assert_eq!(
            spend_source(&mut db, &bad, operation, 100),
            Some(ConsoleError::bad_request("invalid_proxy_source"))
        );
    }
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 0);
    assert_eq!(
        spend_source(&mut db, &bad, Operation::PasswordChange, 100),
        None
    );
}

#[test]
fn counter_ignores_expired_rows_and_resets_without_prior_cleanup() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let source = ClientSource::Resolved(Ipv4Addr::new(192, 0, 2, 10).into());
    let limiter = Limiter {
        source: &source,
        key: &[7; 32],
    };
    for _ in 0..12 {
        assert_eq!(
            spend_source(&mut db, &source, Operation::Login, 1_000),
            None
        );
    }
    // Bypass Management::begin cleanup to prove counter/increment never emit retry_after_ms == 0.
    let tx = db.transaction().unwrap();
    limiter
        .throttle(&tx, Operation::Login, 1_000 + WINDOW_MS)
        .unwrap();
    let (attempts, expires): (u32, i64) = tx
        .query_row(
            "SELECT attempts, expires FROM console_attempts WHERE scope='login'",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(attempts, 1);
    assert_eq!(expires, i64::try_from(1_000 + 2 * WINDOW_MS).unwrap());
    tx.commit().unwrap();
}
