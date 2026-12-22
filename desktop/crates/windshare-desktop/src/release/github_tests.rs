use super::{Failure, ReleaseVersion, parse};

#[test]
fn only_published_stable_tags_are_accepted() {
    let response = br#"{"tag_name":"v1.2.3","draft":false,"prerelease":false,"html_url":"https://example.com","assets":[]}"#;
    assert_eq!(
        parse(response).unwrap(),
        ReleaseVersion::parse("v1.2.3").unwrap()
    );
    for invalid in [
        r#"{"tag_name":"v1.2.3","draft":true,"prerelease":false}"#,
        r#"{"tag_name":"v1.2.3","draft":false,"prerelease":true}"#,
        r#"{"tag_name":"v1.2.3-beta","draft":false,"prerelease":false}"#,
        r#"{"tag_name":"v1.2.3","prerelease":false}"#,
        r#"{"tag_name":123,"draft":false,"prerelease":false}"#,
        r#"{"message":"API rate limit exceeded"}"#,
        "<html>",
    ] {
        assert_eq!(
            parse(invalid.as_bytes()),
            Err(Failure::InvalidRelease),
            "{invalid}"
        );
    }
}
