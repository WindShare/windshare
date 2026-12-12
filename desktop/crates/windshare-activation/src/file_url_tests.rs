use super::*;

#[test]
fn file_url_decoder_accepts_local_paths_folders_unicode_and_raw_bytes() {
    assert_eq!(
        parse_file_url_bytes("file:///Users/alice/hello%20world.txt"),
        Ok(b"/Users/alice/hello world.txt".to_vec())
    );
    assert_eq!(
        parse_file_url_bytes("file://localhost/Users/alice/Folder/"),
        Ok(b"/Users/alice/Folder".to_vec())
    );
    assert_eq!(
        parse_file_url_bytes("FILE://LOCALHOST/Users/alice/%E8%B5%84%E6%96%99.txt"),
        Ok("/Users/alice/资料.txt".as_bytes().to_vec())
    );
    assert_eq!(parse_file_url_bytes("file:///"), Ok(b"/".to_vec()));
    assert_eq!(
        parse_file_url_bytes("file:///Users/alice/name%3F%23.txt"),
        Ok(b"/Users/alice/name?#.txt".to_vec())
    );
    assert_eq!(
        parse_file_url_bytes("file:///tmp/raw%FFbyte"),
        Ok(vec![
            b'/', b't', b'm', b'p', b'/', b'r', b'a', b'w', 0xff, b'b', b'y', b't', b'e'
        ])
    );
}

#[test]
fn file_url_decoder_distinguishes_non_local_and_malformed_inputs() {
    for non_local in [
        "https://example.com/file.txt",
        "windshare://share/123",
        "mailto:alice@example.com",
        "data:text/plain;base64,SGVsbG8=",
        "tel:+1-555-0100",
        "custom+scheme-1.0:payload",
        "file://fileserver.local/share/file.txt",
        "file://fileserver.local",
        "file://fileserver.local?query=1",
        "file://fileserver.local#frag",
    ] {
        assert_eq!(
            parse_file_url_bytes(non_local),
            Err(SelectionUrlError::NonLocal),
            "expected {non_local:?} to be rejected as non-local"
        );
    }

    for malformed in [
        "",
        "/Users/alice/file.txt",
        "/Users/alice/foo:bar.txt",
        "://example.com/file.txt",
        "123://example.com/file.txt",
        "bad scheme:payload",
        "file:",
        "file:/Users/alice/file.txt",
        "file://",
        "file://localhost",
        "file://?query=1",
        "file://#frag",
        "file://localhost?query=1",
        "file:///Users/alice/file?query=1",
        "file:///Users/alice/file#frag",
        "file:///Users/alice/%00null",
        "file:///tmp/a%2Fb",
        "file:///tmp/a%2fb",
        "file:///tmp/a\rb",
        "file:///Users/alice/%2",
        "file:///Users/alice/%ZZbad",
        "file:///Users/alice/../etc/passwd",
        "file:///Users/alice/%2e%2e/secret",
        "file:///Users/alice/.%2E/secret",
    ] {
        assert_eq!(
            parse_file_url_bytes(malformed),
            Err(SelectionUrlError::Malformed),
            "expected {malformed:?} to be rejected as malformed"
        );
    }
}

#[test]
fn selection_url_errors_expose_distinct_diagnostic_reasons() {
    let variants = [
        SelectionUrlError::Empty,
        SelectionUrlError::TooManyItems,
        SelectionUrlError::NonLocal,
        SelectionUrlError::Unresolvable,
        SelectionUrlError::Malformed,
    ];
    let mut reasons = std::collections::HashSet::new();
    for error in variants {
        let reason = error.reason();
        assert_ne!(reason, "");
        assert_eq!(error.to_string(), reason);
        assert!(reasons.insert(reason), "duplicate reason {reason}");
    }
}
