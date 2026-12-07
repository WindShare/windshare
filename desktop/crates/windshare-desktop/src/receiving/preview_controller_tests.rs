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

#[test]
fn decode_image_payload_rejects_crafted_vp8x_bomb_before_decoder() {
    // 48-byte crafted VP8X(1x1, flags=0) + VP8 (16383x16383) payload.
    let mut bytes = Vec::with_capacity(48);
    bytes.extend_from_slice(b"RIFF");
    bytes.extend_from_slice(&40u32.to_le_bytes());
    bytes.extend_from_slice(b"WEBP");
    bytes.extend_from_slice(b"VP8X");
    bytes.extend_from_slice(&10u32.to_le_bytes());
    bytes.extend_from_slice(&[0; 10]); // 1x1 canvas, flags = 0
    bytes.extend_from_slice(b"VP8 ");
    bytes.extend_from_slice(&10u32.to_le_bytes());
    bytes.extend_from_slice(&[0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a]);
    bytes.extend_from_slice(&16383u16.to_le_bytes());
    bytes.extend_from_slice(&16383u16.to_le_bytes());
    assert_eq!(bytes.len(), 48);

    let outcome = decode_image_payload(
        ReceivePreviewImageFormat::Webp,
        bytes.len() as u64,
        1,
        1,
        bytes,
        SvgRenderer::new(Arc::new(())),
    );
    assert!(matches!(
        outcome,
        FetchOutcome::Failed(PreviewFailureReason::Corrupt)
    ));

    // Minimal valid 1x1 lossless WebP (VP8L) still decodes cleanly through the pre-check.
    let valid_1x1_webp: Vec<u8> = vec![
        b'R', b'I', b'F', b'F', 26, 0, 0, 0, b'W', b'E', b'B', b'P', b'V', b'P', b'8', b'L', 13, 0,
        0, 0, 0x2f, 0x00, 0x00, 0x00, 0x10, 0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xfe, 0x07, 0x00,
    ];
    let ok = decode_image_payload(
        ReceivePreviewImageFormat::Webp,
        valid_1x1_webp.len() as u64,
        1,
        1,
        valid_1x1_webp,
        SvgRenderer::new(Arc::new(())),
    );
    assert!(matches!(
        ok,
        FetchOutcome::Ready(DecodedPreview::Image {
            width: 1,
            height: 1,
            ..
        })
    ));
}
