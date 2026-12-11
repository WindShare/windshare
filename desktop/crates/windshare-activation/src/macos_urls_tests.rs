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
fn file_url_decoder_rejects_non_local_malformed_and_traversal_urls() {
    for rejected in [
        "",
        "/Users/alice/file.txt",
        "https://example.com/file.txt",
        "windshare://share/123",
        "file://fileserver.local/share/file.txt",
        "file://",
        "file:///Users/alice/file?query=1",
        "file:///Users/alice/file#frag",
        "file:///Users/alice/%00null",
        "file:///Users/alice/%2",
        "file:///Users/alice/%ZZbad",
        "file:///Users/alice/../etc/passwd",
        "file:///Users/alice/%2e%2e/secret",
    ] {
        assert_eq!(
            parse_file_url_bytes(rejected),
            Err(NON_LOCAL_ERROR),
            "expected {rejected:?} to be rejected"
        );
    }
}

#[test]
fn icloud_placeholder_and_dataless_flag_classifiers_match_macos_stubs() {
    assert!(is_icloud_placeholder_name(b".report.pdf.icloud"));
    assert!(is_icloud_placeholder_name(b"..hidden.icloud"));
    assert!(!is_icloud_placeholder_name(b".icloud"));
    assert!(!is_icloud_placeholder_name(b"notes.icloud"));
    assert!(!is_icloud_placeholder_name(b"report.pdf"));

    assert!(is_dataless_flags(0x4000_0000));
    assert!(is_dataless_flags(0x4000_0001));
    assert!(!is_dataless_flags(0));
    assert!(!is_dataless_flags(0x0000_0002));
}

#[test]
fn macos_psn_classifier_only_matches_launch_services_tokens() {
    assert!(is_macos_psn_arg("-psn_0_123456"));
    assert!(is_macos_psn_arg("-psn_1"));
    assert!(!is_macos_psn_arg("-psn_"));
    assert!(!is_macos_psn_arg("-psn_0_abc"));
    assert!(!is_macos_psn_arg("--psn_0_123"));
    assert!(!is_macos_psn_arg("--compact"));
}
