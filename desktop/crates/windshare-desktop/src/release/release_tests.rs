use super::{Activity, DesktopBuild, History, InstallChannel, ReleaseVersion, cache};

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
fn checks_coalesce_and_failed_refresh_keeps_the_known_update() {
    let mut checks = History::default();
    let current = version("v0.1.9");
    let next = version("v0.2.0");
    assert!(checks.begin());
    assert!(!checks.begin());
    assert_eq!(checks.finish(Some(next)), cache::CHECK_INTERVAL);
    assert_eq!(checks.available(current), Some(next));
    assert_eq!(checks.available(next), None);
    assert_eq!(checks.available(version("v0.3.0")), None);
    assert!(checks.begin());
    assert_eq!(checks.finish(None), cache::RETRY_INTERVAL);
    assert_eq!(checks.activity, Activity::Failed);
    assert_eq!(checks.available(current), Some(next));
    assert!(checks.begin());
    checks.finish(Some(current));
    assert_eq!(checks.activity, Activity::Idle);
    assert_eq!(checks.available(current), None);
}
