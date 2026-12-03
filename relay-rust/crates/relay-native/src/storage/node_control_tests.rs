use super::*;
use crate::Endpoint;
use std::path::Path;
use windshare_relay_access::{entitlement::DAY_SECONDS, usage::UsageRecord};

const ISSUER_A: Issuer = [1; 32];
const ISSUER_B: Issuer = [2; 32];
const NODE: [u8; 32] = [3; 32];

fn open(path: &Path) -> Database {
    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    Database::open(path, relay).unwrap()
}

fn records(account: u8, created_at: u64, bytes: u64) -> Vec<UsageRecord> {
    vec![UsageRecord {
        priority_intervals: Vec::new(),
        account: [account; 16],
        day: created_at / DAY_SECONDS,
        bytes,
    }]
}

fn query_plan(db: &Database, issuer: Issuer) -> Vec<String> {
    let connection = db.0.connection.lock().unwrap();
    let sql = format!("EXPLAIN QUERY PLAN {NEXT_USAGE_BATCH_SQL}");
    let mut statement = connection.prepare(&sql).unwrap();
    let details = statement
        .query_map([issuer.as_slice()], |row| row.get::<_, String>(3))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    drop(statement);
    drop(connection);
    details
}

fn assert_indexed_queue_plan(plan: &[String]) {
    let summary = plan.join("\n");
    assert!(
        summary.contains("USING INDEX usage_outbox_queue"),
        "expected queue index in query plan, got:\n{summary}"
    );
    assert!(
        !summary.contains("SCAN usage_outbox") && !summary.contains("TEMP B-TREE"),
        "expected no table scan or temporary sort, got:\n{summary}"
    );
}

#[test]
fn next_usage_batch_uses_queue_index_and_preserves_fifo_order_across_clock_steps() {
    let directory = tempfile::tempdir().unwrap();
    let db = open(&directory.path().join("node.db"));
    db.initialize_control(0).unwrap();

    // Without a cursor, an empty outbox reports Empty rather than WaitingForCursor.
    assert!(!db.has_usage_cursor(ISSUER_A).unwrap());
    assert!(!db.has_pending_usage(ISSUER_A).unwrap());
    assert!(!db.needs_usage_cursor_bootstrap(ISSUER_A).unwrap());
    assert_eq!(
        db.next_usage_batch(ISSUER_A, NODE).unwrap(),
        NextUsageBatch::Empty
    );

    let other_issuer = records(1, DAY_SECONDS, 17);
    let first = records(2, DAY_SECONDS + 120, 20);
    // Simulate a backward NTP clock step on the second batch: insertion slot order must win.
    let stepped_back = records(3, DAY_SECONDS + 60, 30);
    let third = records(4, DAY_SECONDS + 180, 40);

    db.enqueue_usage(
        ISSUER_B,
        NODE,
        DAY_SECONDS,
        std::slice::from_ref(&other_issuer),
    )
    .unwrap();
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 120,
        std::slice::from_ref(&first),
    )
    .unwrap();
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 60,
        std::slice::from_ref(&stepped_back),
    )
    .unwrap();
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 180,
        std::slice::from_ref(&third),
    )
    .unwrap();

    assert_indexed_queue_plan(&query_plan(&db, ISSUER_A));

    // Before the authority cursor is synced, queued batches stay durable and unstamped.
    assert!(!db.has_usage_cursor(ISSUER_A).unwrap());
    assert!(db.has_pending_usage(ISSUER_A).unwrap());
    assert!(db.needs_usage_cursor_bootstrap(ISSUER_A).unwrap());
    assert_eq!(
        db.next_usage_batch(ISSUER_A, NODE).unwrap(),
        NextUsageBatch::WaitingForCursor
    );

    db.sync_usage_cursor(ISSUER_A, 10).unwrap();
    db.sync_usage_cursor(ISSUER_B, 0).unwrap();
    assert!(!db.needs_usage_cursor_bootstrap(ISSUER_A).unwrap());

    for (expected_seq, expected_records) in [(11, &first), (12, &stepped_back), (13, &third)] {
        let NextUsageBatch::Ready(next) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
            panic!("expected stamped usage batch");
        };
        assert_eq!(next.seq.get(), expected_seq);
        assert_eq!(
            next.batch.body,
            ReportBody::Usage {
                seq: NonZeroU64::new(expected_seq).unwrap(),
                records: expected_records.clone(),
            }
        );
        // Repeated pops before acknowledgement keep the exact stamped sequence and batch ID.
        assert_eq!(
            db.next_usage_batch(ISSUER_A, NODE).unwrap(),
            NextUsageBatch::Ready(next.clone())
        );
        let has_more = db
            .acknowledge_usage(ISSUER_A, next.slot, next.seq.get())
            .unwrap();
        assert_eq!(has_more, expected_seq < 13);
    }
    assert_eq!(
        db.next_usage_batch(ISSUER_A, NODE).unwrap(),
        NextUsageBatch::Empty
    );

    let NextUsageBatch::Ready(other) = db.next_usage_batch(ISSUER_B, NODE).unwrap() else {
        panic!("expected stamped usage batch for second issuer");
    };
    assert_eq!(other.seq.get(), 1);
    assert_eq!(
        other.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: other_issuer,
        }
    );
}

#[test]
fn superseded_stamped_batches_are_quarantined_without_blocking_newer_usage() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(DAY_SECONDS).unwrap();
    db.sync_usage_cursor(ISSUER_A, 5).unwrap();

    let old_records = records(4, DAY_SECONDS, 100);
    let fresh_records = records(5, DAY_SECONDS + 60, 200);
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS,
        std::slice::from_ref(&old_records),
    )
    .unwrap();
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 60,
        std::slice::from_ref(&fresh_records),
    )
    .unwrap();

    // Stamp the first batch as seq=6 (simulating an old backup captured before seq=6..8 were acked).
    let NextUsageBatch::Ready(stamped) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected stamped batch");
    };
    assert_eq!(stamped.seq.get(), 6);

    // Authority later confirms acknowledged_seq=8 via Status.
    db.sync_usage_cursor(ISSUER_A, 8).unwrap();

    let NextUsageBatch::Ready(next) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected next batch after quarantining superseded entry");
    };
    assert_eq!(next.seq.get(), 9);
    assert_eq!(
        next.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(9).unwrap(),
            records: fresh_records,
        }
    );

    let sql = rusqlite::Connection::open(&path).unwrap();
    let (reason, seq): (String, Option<i64>) = sql
        .query_row(
            "SELECT reason,seq FROM usage_outbox_quarantine WHERE slot=?1",
            [stamped.slot],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(reason, "usage_sequence_superseded");
    assert_eq!(seq, Some(6));
}

#[test]
fn quarantine_conflicting_usage_moves_matching_stamped_row_and_advances_cursor() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(DAY_SECONDS).unwrap();
    db.sync_usage_cursor(ISSUER_A, 5).unwrap();

    let conflicting = records(4, DAY_SECONDS, 100);
    let follow_up = records(5, DAY_SECONDS + 60, 200);
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS,
        std::slice::from_ref(&conflicting),
    )
    .unwrap();
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 60,
        std::slice::from_ref(&follow_up),
    )
    .unwrap();

    let NextUsageBatch::Ready(stamped) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected stamped batch");
    };
    assert_eq!(stamped.seq.get(), 6);

    // A mismatched sequence guard must leave the row untouched.
    assert_eq!(
        db.quarantine_conflicting_usage(ISSUER_A, stamped.slot, NonZeroU64::new(5).unwrap())
            .unwrap(),
        UsageConflictOutcome {
            quarantined: false,
            has_more: true,
        }
    );
    assert_eq!(
        db.next_usage_batch(ISSUER_A, NODE).unwrap(),
        NextUsageBatch::Ready(stamped.clone())
    );

    // Matching sequence atomically quarantines the conflicting row and advances cursor to 6.
    assert_eq!(
        db.quarantine_conflicting_usage(ISSUER_A, stamped.slot, stamped.seq)
            .unwrap(),
        UsageConflictOutcome {
            quarantined: true,
            has_more: true,
        }
    );
    // Re-running on an already-quarantined slot is idempotent.
    assert_eq!(
        db.quarantine_conflicting_usage(ISSUER_A, stamped.slot, stamped.seq)
            .unwrap(),
        UsageConflictOutcome {
            quarantined: false,
            has_more: true,
        }
    );

    let NextUsageBatch::Ready(next) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected follow-up batch stamped after conflict");
    };
    assert_eq!(next.seq.get(), 7);
    assert_eq!(
        next.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(7).unwrap(),
            records: follow_up,
        }
    );

    let sql = rusqlite::Connection::open(&path).unwrap();
    let (reason, seq, raw_records): (String, Option<i64>, Vec<u8>) = sql
        .query_row(
            "SELECT reason,seq,records FROM usage_outbox_quarantine WHERE slot=?1",
            [stamped.slot],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .unwrap();
    assert_eq!(reason, USAGE_SEQUENCE_CONFLICT_REASON);
    assert_eq!(seq, Some(6));
    assert_eq!(
        serde_json::from_slice::<Vec<UsageRecord>>(&raw_records).unwrap(),
        conflicting
    );
}
