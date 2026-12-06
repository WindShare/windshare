use super::*;

fn host_failure(code: &str, engine_code: Option<&str>) -> Failure {
    let mut failure = Failure::new(code, "preview failed");
    failure.engine_code = engine_code.map(str::to_owned);
    failure
}

#[test]
fn maps_source_changed_host_failures_to_canonical_revision_changed() {
    for err in [
        ReceivePreviewError::RevisionChanged,
        ReceivePreviewError::Failed(Box::new(host_failure(
            "preview_failed",
            Some("source_changed"),
        ))),
        ReceivePreviewError::Failed(Box::new(host_failure("receive_needs_new_link", None))),
    ] {
        let outcome = map_preview_error(err);
        assert!(
            matches!(
                outcome,
                FetchOutcome::Failed(PreviewFailureReason::RevisionChanged)
            ),
            "expected canonical RevisionChanged"
        );
    }

    let transient = map_preview_error(ReceivePreviewError::Failed(Box::new(host_failure(
        "preview_failed",
        Some("session_failed"),
    ))));
    assert!(matches!(
        transient,
        FetchOutcome::Failed(PreviewFailureReason::Host(_))
    ));
}

#[test]
fn failure_reason_gates_fallback_download_and_retry_by_link_viability() {
    for viable in [
        PreviewFailureReason::Unsupported,
        PreviewFailureReason::TooLarge,
        PreviewFailureReason::Corrupt,
        PreviewFailureReason::Host(host_failure("preview_failed", Some("session_failed"))),
        PreviewFailureReason::Host(host_failure("preview_failed", Some("unexpected"))),
    ] {
        assert!(!viable.is_source_changed());
        assert!(viable.allows_original_download());
        assert!(viable.allows_retry());
        assert!(viable.allows_inline_dismiss());
        assert!(viable.suppresses_auto_preview_error());
    }

    let drift = PreviewFailureReason::RevisionChanged;
    assert!(drift.is_source_changed());
    assert!(!drift.allows_original_download());
    assert!(!drift.allows_retry());
    assert!(!drift.allows_inline_dismiss());
    assert!(!drift.suppresses_auto_preview_error());

    for terminal in [
        PreviewFailureReason::SessionUnavailable,
        PreviewFailureReason::Host(host_failure("preview_failed", Some("share_stopped"))),
        PreviewFailureReason::Host(host_failure("preview_failed", Some("relay_access_denied"))),
    ] {
        assert!(!terminal.is_source_changed());
        assert!(!terminal.allows_original_download());
        assert!(!terminal.allows_retry());
        assert!(terminal.allows_inline_dismiss());
        assert!(terminal.suppresses_auto_preview_error());
    }
}
