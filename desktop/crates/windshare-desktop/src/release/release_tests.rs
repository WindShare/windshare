use super::{Activity, DesktopBuild, InstallChannel, ReleaseVersion, Trigger};

fn version(tag: &str) -> ReleaseVersion {
    ReleaseVersion::parse(tag).unwrap()
}

#[test]
fn only_stamped_native_releases_can_check() {
    let tag = Some(" v0.2.0\n");
    let release = DesktopBuild::detect(InstallChannel::Release, tag);
    assert_eq!(release.comparable(false), Some(version("v0.2.0")));
    assert_eq!(release.comparable(true), None);
    let dev = DesktopBuild::detect(InstallChannel::Development, tag);
    assert_eq!(dev, DesktopBuild::Development);
    assert_eq!(dev.comparable(false), None);
    for stamp in [None, Some(""), Some("0.1.0"), Some("v0.2.1-rc.1")] {
        let build = DesktopBuild::detect(InstallChannel::Release, stamp);
        assert_eq!(build, DesktopBuild::UnstampedRelease);
        assert_eq!(build.comparable(false), None);
    }
}

#[test]
fn version_tags_are_canonical_and_ordered_numerically() {
    for invalid in [
        "1.2.3",
        "V1.2.3",
        "v1.2",
        "v1.2.3.0",
        "v+1.2.3",
        "v01.2.3",
        "v1.02.3",
        "v1.2.03",
        "v1.2.-3",
        "v1..3",
        "v1.2.3-rc1",
        "v1.2.3+build",
        "v1.2.3\n",
        "v18446744073709551616.0.0",
    ] {
        assert_eq!(ReleaseVersion::parse(invalid), None, "{invalid:?}");
    }
    let versions = [
        "v0.0.0", "v0.2.9", "v0.2.10", "v0.10.0", "v1.0.0", "v10.0.0",
    ];
    for pair in versions.windows(2) {
        assert!(version(pair[0]) < version(pair[1]));
        assert_eq!(version(pair[1]).to_string(), pair[1]);
    }
}

#[test]
fn a_manual_check_waits_for_restore_and_coalesces_repeated_requests() {
    let mut activity = Activity::Restoring;
    assert!(!activity.begin(Trigger::Manual));
    assert_eq!(activity, Activity::ManualQueued);
    assert!(!activity.begin(Trigger::Manual));
    assert!(activity.checking());
    let queued = activity.restored().unwrap();
    assert_eq!(queued, Trigger::Manual);
    assert!(activity.begin(queued));
    assert!(!activity.begin(Trigger::Manual));
    assert!(!activity.begin(Trigger::Automatic));
    assert!(activity.checking());
    let mut untouched = Activity::Restoring;
    assert_eq!(untouched.restored(), None);
    assert_eq!(untouched, Activity::Idle);
}

#[test]
fn only_a_failed_manual_check_requests_retry_feedback() {
    assert_eq!(
        Activity::finished(Trigger::Automatic, false),
        Activity::Idle
    );
    let mut failed = Activity::finished(Trigger::Manual, false);
    assert_eq!(failed, Activity::ManualFailure);
    assert!(failed.begin(Trigger::Manual));
    for trigger in [Trigger::Automatic, Trigger::Manual] {
        assert_eq!(Activity::finished(trigger, true), Activity::Idle);
    }
}
