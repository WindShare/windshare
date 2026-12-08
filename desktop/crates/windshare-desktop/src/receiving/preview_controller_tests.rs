use super::*;
use crate::localization::{Language, Text};
use windshare_host::Failure;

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
fn host_failure_message_preserves_engine_codes_and_localizes_transport_fallback() {
    let raw_eof = PreviewFailureReason::Host(Failure::new(
        "preview_failed",
        "failed to fill whole buffer",
    ));
    for locale in [Language::English, Language::SimplifiedChinese] {
        let msg = raw_eof.message(locale);
        assert_eq!(msg, locale.text(Text::PreviewFailedError));
        assert!(!msg.contains("failed to fill whole buffer"));
    }

    for engine_code in ["share_stopped", "session_failed", "deadline"] {
        let failure = host_failure("preview_failed", Some(engine_code));
        let reason = PreviewFailureReason::Host(failure.clone());
        for locale in [Language::English, Language::SimplifiedChinese] {
            let expected = locale
                .engine_failure_message(&failure)
                .expect("expected localized engine code message");
            assert_eq!(reason.message(locale), expected);
            assert_ne!(
                reason.message(locale),
                locale.text(Text::PreviewFailedError)
            );
        }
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

#[test]
fn decode_image_payload_rejects_crafted_jpeg_oom_bombs_before_decoder() {
    let fake_1x1_sof = [
        0xff_u8, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01, 0x00, 0x01, 0x01, 0x01, 0x11, 0x00,
    ];
    let real_65535_tail = [
        0xff_u8, 0xc0, 0x00, 0x11, 0x08, 0xff, 0xff, 0xff, 0xff, 0x03, 0x01, 0x11, 0x00, 0x02,
        0x11, 0x00, 0x03, 0x11, 0x00, 0xff, 0xda, 0x00, 0x0c, 0x03, 0x01, 0x00, 0x02, 0x00, 0x03,
        0x00, 0x00, 0x3f, 0x00,
    ];

    // 1. 47-byte missing-0xFF-prefix bomb (would allocate 12 GiB in zune-jpeg).
    let mut missing_prefix = vec![0xff_u8, 0xd8];
    missing_prefix.extend_from_slice(&fake_1x1_sof[1..]);
    missing_prefix.extend_from_slice(&real_65535_tail);

    // 2. 54-byte APP0 length=6 off-by-one bomb (valid T.81 prefix, 12 GiB in zune-jpeg 0.5.15).
    let mut app0_len6 = vec![0xff_u8, 0xd8, 0xff, 0xe0, 0x00, 0x06, 0, 0, 0, 0];
    app0_len6.extend_from_slice(&fake_1x1_sof);
    app0_len6.extend_from_slice(&real_65535_tail);

    // 3. 48-byte SOF3(1x1) + SOF0(65535x65535) bomb (SOF3 skipped as UNKNOWN by zune-jpeg 0.5.15).
    let mut sof3_mask = vec![0xff_u8, 0xd8];
    let mut fake_sof3 = fake_1x1_sof;
    fake_sof3[1] = 0xc3;
    sof3_mask.extend_from_slice(&fake_sof3);
    sof3_mask.extend_from_slice(&real_65535_tail);

    for bomb in [missing_prefix, app0_len6, sof3_mask] {
        let outcome = decode_image_payload(
            ReceivePreviewImageFormat::Jpeg,
            bomb.len() as u64,
            1,
            1,
            bomb,
            SvgRenderer::new(Arc::new(())),
        );
        assert!(matches!(
            outcome,
            FetchOutcome::Failed(PreviewFailureReason::Corrupt)
        ));
    }

    // Minimal valid 1x1 baseline JPEG still decodes cleanly through the pre-check.
    let valid_1x1_jpeg: Vec<u8> = vec![
        0xff, 0xd8, 0xff, 0xdb, 0x00, 0x84, 0x00, 0x10, 0x0b, 0x0c, 0x0e, 0x0c, 0x0a, 0x10, 0x0e,
        0x0d, 0x0e, 0x12, 0x11, 0x10, 0x13, 0x18, 0x28, 0x1a, 0x18, 0x16, 0x16, 0x18, 0x31, 0x23,
        0x25, 0x1d, 0x28, 0x3a, 0x33, 0x3d, 0x3c, 0x39, 0x33, 0x38, 0x37, 0x40, 0x48, 0x5c, 0x4e,
        0x40, 0x44, 0x57, 0x45, 0x37, 0x38, 0x50, 0x6d, 0x51, 0x57, 0x5f, 0x62, 0x67, 0x68, 0x67,
        0x3e, 0x4d, 0x71, 0x79, 0x70, 0x64, 0x78, 0x5c, 0x65, 0x67, 0x63, 0x01, 0x11, 0x12, 0x12,
        0x18, 0x15, 0x18, 0x2f, 0x1a, 0x1a, 0x2f, 0x63, 0x42, 0x38, 0x42, 0x63, 0x63, 0x63, 0x63,
        0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63,
        0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63,
        0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63, 0x63,
        0x63, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01, 0x00, 0x01, 0x01, 0x01, 0x11, 0x00, 0xff,
        0xc4, 0x00, 0xd2, 0x00, 0x00, 0x01, 0x05, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x00, 0x00,
        0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09,
        0x0a, 0x0b, 0x10, 0x00, 0x02, 0x01, 0x03, 0x03, 0x02, 0x04, 0x03, 0x05, 0x05, 0x04, 0x04,
        0x00, 0x00, 0x01, 0x7d, 0x01, 0x02, 0x03, 0x00, 0x04, 0x11, 0x05, 0x12, 0x21, 0x31, 0x41,
        0x06, 0x13, 0x51, 0x61, 0x07, 0x22, 0x71, 0x14, 0x32, 0x81, 0x91, 0xa1, 0x08, 0x23, 0x42,
        0xb1, 0xc1, 0x15, 0x52, 0xd1, 0xf0, 0x24, 0x33, 0x62, 0x72, 0x82, 0x09, 0x0a, 0x16, 0x17,
        0x18, 0x19, 0x1a, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2a, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39,
        0x3a, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58,
        0x59, 0x5a, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x73, 0x74, 0x75, 0x76, 0x77,
        0x78, 0x79, 0x7a, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a, 0x92, 0x93, 0x94, 0x95,
        0x96, 0x97, 0x98, 0x99, 0x9a, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xb2,
        0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xc2, 0xc3, 0xc4, 0xc5, 0xc6, 0xc7, 0xc8,
        0xc9, 0xca, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda, 0xe1, 0xe2, 0xe3, 0xe4,
        0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8, 0xf9,
        0xfa, 0xff, 0xda, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3f, 0x00, 0xf4, 0x0a, 0xff, 0xd9,
    ];
    let ok = decode_image_payload(
        ReceivePreviewImageFormat::Jpeg,
        valid_1x1_jpeg.len() as u64,
        1,
        1,
        valid_1x1_jpeg,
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
