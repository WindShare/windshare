use super::{REPORT_EVERY, RejectionCounts};

#[test]
fn reports_sparse_rejections_and_batches_per_operation() {
    let mut counts = RejectionCounts::default();
    assert_eq!(counts.record("login", 0), Some(1));
    assert_eq!(counts.record("login", 0), None);
    assert_eq!(counts.record("logout", 0), Some(1));
    assert_eq!(counts.record("login", 1), Some(2));
    for _ in 1..REPORT_EVERY {
        assert_eq!(counts.record("login", 1), None);
    }
    assert_eq!(counts.record("login", 1), Some(REPORT_EVERY));
    assert_eq!(counts.record("login", 2), Some(1));
}
