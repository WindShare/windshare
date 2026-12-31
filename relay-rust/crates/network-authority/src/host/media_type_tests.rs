use super::is_json;

#[test]
fn accepts_valid_json_media_types_and_quoted_parameters() {
    for valid in [
        "application/json",
        "Application/JSON",
        "application/json; charset=utf-8",
        "Application/JSON; Charset=UTF-8",
        " \tapplication/json; charset=utf-8\t ",
        r#"application/json; charset="utf-8""#,
        r#"application/json; profile="a,b;c""#,
    ] {
        assert!(
            is_json(Some(valid)),
            "expected valid JSON media type: {valid:?}"
        );
    }
}

#[test]
fn rejects_folded_duplicate_and_malformed_content_types() {
    for invalid in [
        "application/json; charset=utf-8, text/plain",
        "Application/JSON; charset=utf-8, application/json",
        "application/json, text/plain",
        r#"application/json; charset="unterminated"#,
        "application/json; ;",
        "application/json; bad param=1",
        "application/json\u{00a0}",
        "application/json; charset=utf-8\r\n",
        "text/plain",
        "application/cbor",
        "",
    ] {
        assert!(
            !is_json(Some(invalid)),
            "expected invalid/folded Content-Type to be rejected: {invalid:?}"
        );
    }
    assert!(!is_json(None));
}
