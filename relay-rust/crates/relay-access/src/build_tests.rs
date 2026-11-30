use super::*;
use alloc::format;

const SAMPLE_COMMIT: &str = "0123456789abcdef0123456789abcdef01234567";

#[test]
fn valid_release_and_revision_builds_round_trip_and_format() {
    let release = NodeBuild::from_parts(Some("v0.1.7"), SAMPLE_COMMIT, false).unwrap();
    assert_eq!(release.release_str(), Some("v0.1.7"));
    assert_eq!(release.commit().as_str(), SAMPLE_COMMIT);
    assert_eq!(release.short_commit(), "01234567");
    assert!(!release.is_dirty());
    assert_eq!(format!("{release}"), format!("v0.1.7 ({SAMPLE_COMMIT})"));
    let json = serde_json::to_string(&release).unwrap();
    assert!(!json.contains("dirty"));
    assert_eq!(serde_json::from_str::<NodeBuild>(&json).unwrap(), release);

    let clean = NodeBuild::from_parts(None, SAMPLE_COMMIT, false).unwrap();
    assert_eq!(clean.release(), None);
    assert!(!clean.is_dirty());
    assert_eq!(format!("{clean}"), SAMPLE_COMMIT);
    let clean_json = serde_json::to_string(&clean).unwrap();
    assert!(!clean_json.contains("release"));
    assert!(!clean_json.contains("dirty"));
    assert_eq!(
        serde_json::from_str::<NodeBuild>(&clean_json).unwrap(),
        clean
    );

    let dirty = NodeBuild::from_parts(None, SAMPLE_COMMIT, true).unwrap();
    assert!(dirty.is_dirty());
    assert_eq!(format!("{dirty}"), format!("{SAMPLE_COMMIT}-dirty"));
    let dirty_json = serde_json::to_string(&dirty).unwrap();
    assert!(dirty_json.contains("\"dirty\":true"));
    assert_eq!(
        serde_json::from_str::<NodeBuild>(&dirty_json).unwrap(),
        dirty
    );
}

#[test]
fn validation_and_deserialization_reject_malformed_builds() {
    for bad_commit in [
        "",
        "01234567",
        "0123456789ABCDEF0123456789ABCDEF01234567",
        "0123456789abcdef0123456789abcdef0123456g",
        "0123456789abcdef0123456789abcdef012345678",
    ] {
        assert_eq!(
            NodeBuild::from_parts(None, bad_commit, false),
            Err(BuildError::InvalidCommit),
            "expected commit '{bad_commit}' to fail"
        );
        assert_eq!(
            bad_commit.parse::<CommitSha>(),
            Err(BuildError::InvalidCommit)
        );
    }

    for good_release in ["v0.0.0", "v0.1.7", "v1.20.300"] {
        assert!(is_valid_release(good_release), "expected {good_release}");
        assert_eq!(
            good_release.parse::<ReleaseVersion>().unwrap().as_ref(),
            good_release
        );
    }

    for bad_release in [
        "",
        "0.1.7",
        "v01.2.3",
        "v1.02.3",
        "v1.2.03",
        "v1.2",
        "v1.2.3.4",
        "v1.2.a",
        "v0.2.0-rc.1",
        "v1.2.3-",
        "v1.2.3+meta",
        "v18446744073709551616.0.0",
        "v9999999999999999999999999999999999999999999999999999999999999999.0.0",
    ] {
        assert_eq!(
            NodeBuild::from_parts(Some(bad_release), SAMPLE_COMMIT, false),
            Err(BuildError::InvalidRelease),
            "expected release '{bad_release}' to fail"
        );
    }

    assert_eq!(
        NodeBuild::from_parts(Some("v0.1.7"), SAMPLE_COMMIT, true),
        Err(BuildError::DirtyRelease)
    );
    assert_eq!(
        SAMPLE_COMMIT.parse::<CommitSha>().unwrap().as_ref(),
        SAMPLE_COMMIT
    );

    for bad_json in [
        format!(r#"{{"release":"v0.1.7","commit":"{SAMPLE_COMMIT}","dirty":true}}"#),
        r#"{"commit":"short"}"#.to_string(),
        format!(r#"{{"release":"v1.2","commit":"{SAMPLE_COMMIT}"}}"#),
        format!(r#"{{"commit":"{SAMPLE_COMMIT}","extra":1}}"#),
    ] {
        assert!(
            serde_json::from_str::<NodeBuild>(&bad_json).is_err(),
            "expected deserialization to fail for {bad_json}"
        );
    }

    assert!(
        !BuildError::InvalidCommit.to_string().is_empty()
            && !BuildError::InvalidRelease.to_string().is_empty()
            && !BuildError::DirtyRelease.to_string().is_empty()
    );
}
