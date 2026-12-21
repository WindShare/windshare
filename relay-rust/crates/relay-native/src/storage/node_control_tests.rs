use super::*;
use crate::Endpoint;
use std::path::Path;
use windshare_relay_access::{
    entitlement::DAY_SECONDS,
    usage::{DayIntervalMs, MAX_RECORD_INTERVALS, MAX_REPORT_BYTES, UsageRecord},
};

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
fn backlog_sample_is_bounded_per_issuer_and_ages_the_fifo_head() {
    let dir = tempfile::tempdir().unwrap();
    let db = open(&dir.path().join("node.db"));
    db.initialize_control(0).unwrap();
    let batch = records(1, 0, 123);
    let bytes = u64::try_from(serde_json::to_vec(&batch).unwrap().len()).unwrap();
    db.enqueue_usage(ISSUER_B, NODE, 1, std::slice::from_ref(&batch))
        .unwrap();
    assert_eq!(db.usage_backlog(ISSUER_A).unwrap(), None);

    db.enqueue_usage(ISSUER_A, NODE, 100, std::slice::from_ref(&batch))
        .unwrap();
    let limit = usize::try_from(BACKLOG_SAMPLE_LIMIT).unwrap();
    db.enqueue_usage(ISSUER_A, NODE, 90, &vec![batch; limit])
        .unwrap();
    let sample = db.usage_backlog(ISSUER_A).unwrap().unwrap();
    assert_eq!(sample.head_created_at, 100);
    assert_eq!(sample.batches, BACKLOG_SAMPLE_LIMIT);
    assert_eq!(sample.record_bytes, bytes * u64::from(BACKLOG_SAMPLE_LIMIT));
    assert!(sample.truncated);

    db.sync_usage_cursor(ISSUER_A, 0).unwrap();
    let NextUsageBatch::Ready(pending) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected a stamped batch");
    };
    assert_eq!(sample.head_slot, pending.slot);
    db.acknowledge_usage(ISSUER_A, pending.slot, pending.seq.get())
        .unwrap();
    let remaining = db.usage_backlog(ISSUER_A).unwrap().unwrap();
    assert!(!remaining.truncated);
    assert_eq!(remaining.batches, BACKLOG_SAMPLE_LIMIT);
    assert!(remaining.head_slot > sample.head_slot);
    assert_eq!(remaining.head_created_at, 90);
}

#[test]
fn enqueue_usage_rejects_empty_submission() {
    let dir = tempfile::tempdir().unwrap();
    let db = open(&dir.path().join("node.db"));
    db.initialize_control(0).unwrap();

    let err = db
        .enqueue_usage(ISSUER_A, NODE, DAY_SECONDS, &[])
        .unwrap_err();
    assert!(err.to_string().contains("empty usage submission"), "{err}");
    assert!(!db.has_pending_usage(ISSUER_A).unwrap());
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

fn oversized_valid_records(created_at: u64) -> Vec<UsageRecord> {
    let intervals: Vec<_> = (0..u32::try_from(MAX_RECORD_INTERVALS).unwrap())
        .map(|i| DayIntervalMs(2 * i, 2 * i + 1))
        .collect();
    let records: Vec<_> = (1u8..=12)
        .map(|account| UsageRecord {
            account: [account; 16],
            day: (created_at / DAY_SECONDS).saturating_sub(1),
            bytes: 100,
            priority_intervals: intervals.clone(),
        })
        .collect();
    assert!(valid_usage_records(&records, created_at));
    assert!(serde_json::to_vec(&records).unwrap().len() > MAX_REPORT_BYTES);
    records
}

#[derive(Debug, Eq, PartialEq)]
struct QuarantinedRow {
    reason: String,
    seq: Option<i64>,
    batch_id: Option<Vec<u8>>,
    records: Vec<u8>,
}

#[test]
fn oversized_outbox_rows_are_quarantined_without_stamping_or_blocking_later_batches() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(DAY_SECONDS).unwrap();
    db.sync_usage_cursor(ISSUER_A, 0).unwrap();

    let oversized = oversized_valid_records(DAY_SECONDS);
    let oversized_json = serde_json::to_vec(&oversized).unwrap();
    let created_at = i64::try_from(DAY_SECONDS).unwrap();
    let stamped_id = [7u8; 16];

    let sql = rusqlite::Connection::open(&path).unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,NULL,NULL)",
        params![
            ISSUER_A.as_slice(),
            NODE.as_slice(),
            created_at,
            &oversized_json
        ],
    )
    .unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,?5,?6)",
        params![
            ISSUER_A.as_slice(),
            NODE.as_slice(),
            created_at,
            &oversized_json,
            1i64,
            stamped_id.as_slice(),
        ],
    )
    .unwrap();
    drop(sql);

    let follow_up = records(9, DAY_SECONDS + 60, 256);
    db.enqueue_usage(
        ISSUER_A,
        NODE,
        DAY_SECONDS + 60,
        std::slice::from_ref(&follow_up),
    )
    .unwrap();

    let NextUsageBatch::Ready(next) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected valid follow-up batch after quarantining oversized rows");
    };
    assert_eq!(next.seq.get(), 1);
    assert_eq!(
        next.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: follow_up,
        }
    );

    let sql = rusqlite::Connection::open(&path).unwrap();
    let mut statement = sql
        .prepare("SELECT reason,seq,batch_id,records FROM usage_outbox_quarantine ORDER BY slot")
        .unwrap();
    let quarantined: Vec<QuarantinedRow> = statement
        .query_map([], |row| {
            Ok(QuarantinedRow {
                reason: row.get(0)?,
                seq: row.get(1)?,
                batch_id: row.get(2)?,
                records: row.get(3)?,
            })
        })
        .unwrap()
        .collect::<rusqlite::Result<_>>()
        .unwrap();
    assert_eq!(
        quarantined,
        vec![
            QuarantinedRow {
                reason: OVERSIZED_USAGE_BATCH_REASON.to_owned(),
                seq: None,
                batch_id: None,
                records: oversized_json.clone(),
            },
            QuarantinedRow {
                reason: OVERSIZED_USAGE_BATCH_REASON.to_owned(),
                seq: Some(1),
                batch_id: Some(stamped_id.to_vec()),
                records: oversized_json,
            },
        ]
    );
}

#[test]
fn boundary_stamped_and_non_compact_outbox_rows_within_wire_limit_are_not_quarantined() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(DAY_SECONDS).unwrap();
    db.sync_usage_cursor(ISSUER_A, 0).unwrap();

    let created_at = DAY_SECONDS;
    let id = [1u8; 16];
    let seq = NonZeroU64::new(1).unwrap();
    let full_intervals: Vec<_> = (0..u32::try_from(MAX_RECORD_INTERVALS).unwrap())
        .map(|i| DayIntervalMs(2 * i, 2 * i + 1))
        .collect();
    let day = (created_at / DAY_SECONDS).saturating_sub(1);
    let mut boundary_records: Vec<_> = (1u8..=10)
        .map(|account| UsageRecord {
            account: [account; 16],
            day,
            bytes: 100,
            priority_intervals: full_intervals.clone(),
        })
        .collect();
    boundary_records.push(UsageRecord {
        account: [11u8; 16],
        day,
        bytes: 100,
        priority_intervals: Vec::new(),
    });
    let worst_case = crate::storage::usage_batch::Budget::new(ISSUER_A, NODE, created_at).unwrap();
    let signed_len = |records: &[UsageRecord]| {
        let batch = Batch {
            id,
            node: NODE,
            issuer: ISSUER_A,
            created_at,
            body: ReportBody::Usage {
                seq,
                records: records.to_vec(),
            },
        };
        serde_json::to_vec(&batch).unwrap().len() + ed25519_dalek::Signature::BYTE_SIZE
    };
    let (mut low, mut high) = (1usize, full_intervals.len());
    while low < high {
        let mid = low + (high - low).div_ceil(2);
        boundary_records.last_mut().unwrap().priority_intervals = full_intervals[..mid].to_vec();
        if signed_len(&boundary_records) <= MAX_REPORT_BYTES {
            low = mid;
        } else {
            high = mid - 1;
        }
    }
    boundary_records.last_mut().unwrap().priority_intervals = full_intervals[..low].to_vec();
    let boundary_json = serde_json::to_vec(&boundary_records).unwrap();
    assert!(valid_usage_records(&boundary_records, created_at));
    assert!(signed_len(&boundary_records) <= MAX_REPORT_BYTES);
    assert!(
        !worst_case.fits(boundary_json.len()),
        "expected boundary stamped row to sit between exact wire limit and worst-case Budget"
    );

    // Also seed an unstamped row whose raw BLOB has whitespace pushing raw_records.len() above
    // MAX_REPORT_BYTES while its canonical JSON is tiny.
    let compact_follow_up = records(8, DAY_SECONDS + 60, 512);
    let mut padded_json = vec![b' '; MAX_REPORT_BYTES];
    padded_json.extend_from_slice(&serde_json::to_vec(&compact_follow_up).unwrap());

    let sql = rusqlite::Connection::open(&path).unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,?5,?6)",
        params![
            ISSUER_A.as_slice(),
            NODE.as_slice(),
            i64::try_from(created_at).unwrap(),
            &boundary_json,
            1i64,
            id.as_slice(),
        ],
    )
    .unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,NULL,NULL)",
        params![
            ISSUER_A.as_slice(),
            NODE.as_slice(),
            i64::try_from(DAY_SECONDS + 60).unwrap(),
            &padded_json,
        ],
    )
    .unwrap();
    drop(sql);

    let NextUsageBatch::Ready(first) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected boundary stamped batch to remain deliverable");
    };
    assert_eq!(first.seq, seq);
    assert_eq!(first.batch.id, id);
    db.acknowledge_usage(ISSUER_A, first.slot, first.seq.get())
        .unwrap();

    let NextUsageBatch::Ready(second) = db.next_usage_batch(ISSUER_A, NODE).unwrap() else {
        panic!("expected non-compact unstamped batch to stamp cleanly");
    };
    assert_eq!(second.seq.get(), 2);
    assert_eq!(
        second.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(2).unwrap(),
            records: compact_follow_up,
        }
    );

    let sql = rusqlite::Connection::open(&path).unwrap();
    let quarantined: i64 = sql
        .query_row("SELECT COUNT(*) FROM usage_outbox_quarantine", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(quarantined, 0);
}
