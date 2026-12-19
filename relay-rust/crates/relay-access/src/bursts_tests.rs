use super::{BurstRoute, REPORT_EVERY, RejectionCounts};

#[test]
fn shared_budget_keeps_interleaved_batches_and_carry_over_separate() {
    let session = BurstRoute {
        operation: "session",
        bucket: "console",
    };
    let create = BurstRoute {
        operation: "create_credential",
        bucket: "console",
    };
    let mut counts = RejectionCounts::default();
    assert_eq!(counts.record(session, 0), Some(1));
    assert_eq!(counts.record(create, 0), Some(1));
    for _ in 1..REPORT_EVERY {
        assert_eq!(counts.record(session, 0), None);
    }
    assert_eq!(counts.record(create, 0), None);
    assert_eq!(counts.record(session, 0), Some(REPORT_EVERY));
    assert_eq!(counts.record(create, 1), Some(2));
    assert_eq!(counts.record(session, 1), Some(1));
}
