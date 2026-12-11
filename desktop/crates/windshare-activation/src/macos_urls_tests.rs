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
        "file://fileserver.local/share/file.txt",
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
        "file://",
        "file:///Users/alice/file?query=1",
        "file:///Users/alice/file#frag",
        "file:///Users/alice/%00null",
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
fn selection_url_errors_localize_for_english_and_simplified_chinese() {
    assert!(is_chinese_locale(Some("zh-Hans-CN")));
    assert!(is_chinese_locale(Some("zh_CN.UTF-8")));
    assert!(!is_chinese_locale(Some("en-US")));
    assert!(!is_chinese_locale(None));

    for error in [
        SelectionUrlError::Empty,
        SelectionUrlError::TooManyItems,
        SelectionUrlError::NonLocal,
        SelectionUrlError::Malformed,
    ] {
        let en = error.localized_message(Some("en-US"));
        let zh = error.localized_message(Some("zh-Hans"));
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
        assert_ne!(error.reason(), "");
    }
}
