use super::{CHECK_INTERVAL, RETRY_INTERVAL, Record, ReleaseVersion};
use std::time::Duration;

#[test]
fn restart_uses_only_fresh_results_and_ignores_clock_rollback() {
    let record = Record {
        attempted_at: 10,
        latest: Some("v0.3.0".into()),
    };
    let recent = record.recent(15).unwrap();
    assert_eq!(recent.latest, ReleaseVersion::parse("v0.3.0"));
    assert_eq!(
        recent.remaining,
        CHECK_INTERVAL.checked_sub(Duration::from_secs(5)).unwrap()
    );
    assert!(record.recent(9).is_none());
    assert!(record.recent(10 + CHECK_INTERVAL.as_secs()).is_none());
    let corrupt = Record {
        attempted_at: 10,
        latest: Some("invalid".into()),
    };
    assert!(corrupt.recent(11).is_none());
}

#[test]
fn failure_has_a_shorter_cooldown_and_no_version() {
    let record = Record {
        attempted_at: 100,
        latest: None,
    };
    let recent = record.recent(100).unwrap();
    assert_eq!(recent.latest, None);
    assert_eq!(recent.remaining, RETRY_INTERVAL);
    assert!(record.recent(100 + RETRY_INTERVAL.as_secs()).is_none());
}
