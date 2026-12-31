use super::is_json_content_type;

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
        r#"application/json; note="a\"b,c;d"; charset=UTF-8"#,
        r#"application/json; note="""#,
        "application/json; ;",
        "application/json\t;; charset=utf-8 ;\tprofile=v1~beta; x-token=a|b",
    ] {
        assert!(
            is_json_content_type(Some(valid)),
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
        r#"application/json; note="one,two", text/plain"#,
        r#"application/json; note="value"extra"#,
        "application/json; charset=",
        "application/json; charset=; foo=bar",
        "application/json; charset =utf-8",
        "application/json; charset= utf-8",
        "application/json; note=\"a\rb\"",
        "application/json; note=\"a\\\nb\"",
        "application/json; =value",
        "application/json; ;, text/plain",
        "application/json; bad param=1",
        "application/json\u{00a0}",
        "application/json; charset=utf-8\r\n",
        "text/plain",
        "application/cbor",
        "application/problem+json",
        "",
    ] {
        assert!(
            !is_json_content_type(Some(invalid)),
            "expected invalid/folded Content-Type to be rejected: {invalid:?}"
        );
    }
    assert!(!is_json_content_type(None));
}
