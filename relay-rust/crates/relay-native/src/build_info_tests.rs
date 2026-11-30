use super::*;

const COMMIT: &str = "0123456789abcdef0123456789abcdef01234567";

#[test]
fn parse_build_info_handles_release_revision_dirty_and_unstamped_inputs() {
    assert_eq!(parse_build_info(None, None, None), None);
    assert_eq!(parse_build_info(Some(""), Some(""), Some("")), None);
    assert_eq!(parse_build_info(None, Some("   "), None), None);

    let release = parse_build_info(Some("v0.2.0"), Some(COMMIT), Some("false")).unwrap();
    assert_eq!(release.release_str(), Some("v0.2.0"));
    assert_eq!(release.commit().as_str(), COMMIT);
    assert!(!release.is_dirty());
    assert_eq!(
        version_line(Some(&release)),
        format!("wsrelay v0.2.0 ({COMMIT})")
    );

    assert_eq!(
        parse_build_info(Some("v0.2.0-rc.1"), Some(COMMIT), Some("0")),
        None
    );

    let clean = parse_build_info(None, Some(COMMIT), Some("0")).unwrap();
    assert_eq!(clean.release(), None);
    assert!(!clean.is_dirty());
    assert_eq!(version_line(Some(&clean)), format!("wsrelay {COMMIT}"));

    let dirty = parse_build_info(Some(""), Some(COMMIT), Some("true")).unwrap();
    assert_eq!(dirty.release(), None);
    assert!(dirty.is_dirty());
    assert_eq!(
        version_line(Some(&dirty)),
        format!("wsrelay {COMMIT}-dirty")
    );

    assert_eq!(
        parse_build_info(Some("v0.2.0"), Some(COMMIT), Some("1")),
        None
    );
    assert_eq!(parse_build_info(None, Some("not-a-sha"), None), None);
    assert_eq!(version_line(None), "wsrelay unstamped");
}

#[test]
fn compiled_build_info_is_either_valid_or_absent() {
    if let Some(info) = build_info() {
        assert_eq!(info.commit().as_str().len(), 40);
    }
}
