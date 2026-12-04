use super::sanitize_single_line;

#[test]
fn sanitize_single_line_replaces_newlines_and_preserves_plain_text() {
    assert_eq!(
        sanitize_single_line("https://windshare.top/abc#key".into()),
        "https://windshare.top/abc#key"
    );
    assert_eq!(
        sanitize_single_line("line1\r\nline2\n".into()),
        "line1  line2 "
    );
}
