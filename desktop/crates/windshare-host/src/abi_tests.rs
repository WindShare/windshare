use super::Host;

#[test]
fn native_library_starts_authenticates_and_joins_twice() {
    for _ in 0..2 {
        crate::check_host().expect("packaged native host roundtrip");
    }
    let host = Host::start().unwrap();
    assert!(Host::start().is_err(), "one host per application");
    host.close().unwrap();
}

#[test]
fn stop_needs_explicit_release_even_after_a_completed_call() {
    use super::{HostFailure, stopped};
    assert_eq!(stopped(br#"{"abi_version":1,"released":true}"#), Ok(()));
    assert!(matches!(
        stopped(br#"{"abi_version":1,"released":true,"error":"revocation"}"#),
        Err(HostFailure::AfterRelease(_))
    ));
    for response in [
        r#"{"abi_version":1,"error":"still busy"}"#,
        r#"{"abi_version":1}"#,
        r#"{"abi_version":2,"released":true}"#,
        "invalid",
    ] {
        assert!(matches!(
            stopped(response.as_bytes()),
            Err(HostFailure::ReleaseUnconfirmed(_))
        ));
    }
}
