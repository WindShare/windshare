use super::{History, ReleaseVersion, read, write};
use crate::release::history::Status;
use std::{fs, time::Duration};

#[test]
fn restart_after_failed_refresh_recovers_both_the_update_and_the_retry_deadline() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("release.json");
    let current = ReleaseVersion::parse("v0.1.9").unwrap();
    let latest = ReleaseVersion::parse("v0.2.0").unwrap();
    let found = History::Empty.recorded(Some(latest), 10);
    write(&path, found).unwrap();
    let offline = read(&path).unwrap().recorded(None, 15);
    write(&path, offline).unwrap();
    let restored = read(&path).unwrap();
    assert_eq!(restored, offline);
    let review = restored.review(current, 25);
    assert_eq!(review.status, Status::Available(latest));
    assert_eq!(
        review.check_in,
        Duration::from_hours(1)
            .checked_sub(Duration::from_secs(10))
            .unwrap()
    );
}

#[test]
fn reject_noncanonical_cached_versions_and_truncated_records() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("release.json");
    for record in [r#"{"Success":{"checked_at":100,"latest":"v0.02.0"}}"#, "{"] {
        fs::write(&path, record).unwrap();
        assert!(read(&path).is_err());
    }
}
