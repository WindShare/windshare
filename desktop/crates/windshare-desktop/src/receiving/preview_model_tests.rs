use super::*;
use windshare_host::{ReceiveEntry, ReceiveEntryKind};

fn file(id: &str, name: &str, size: Option<u64>) -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: id.into(),
        name: name.into(),
        canonical_path: name.into(),
        size,
        modified_at_ms: None,
    }
}

#[test]
fn classifies_image_gif_text_and_unsupported_files() {
    assert_eq!(
        file_preview_capability("photo.JPG", Some(2 * 1024 * 1024)),
        PreviewCapability::Image { auto_photo: true }
    );
    // Larger than 4 MiB still photo: manual preview only, not auto-fetched.
    assert_eq!(
        file_preview_capability("raw.png", Some(12 * 1024 * 1024)),
        PreviewCapability::Image { auto_photo: false }
    );
    // Larger than 64 MiB still photo: unsupported.
    assert_eq!(
        file_preview_capability("huge.webp", Some(65 * 1024 * 1024)),
        PreviewCapability::Unsupported
    );
    // GIF never auto-previews and caps at 16 MiB.
    assert_eq!(
        file_preview_capability("meme.gif", Some(500_000)),
        PreviewCapability::Image { auto_photo: false }
    );
    assert_eq!(
        file_preview_capability("huge.gif", Some(20 * 1024 * 1024)),
        PreviewCapability::Unsupported
    );
    // Text/log files remain previewable even when huge because host only reads 256 KiB.
    assert_eq!(
        file_preview_capability("server.log", Some(5_000_000_000)),
        PreviewCapability::Text
    );
    assert_eq!(
        file_preview_capability("README", Some(1024)),
        PreviewCapability::Text
    );
    // Archives, binaries, SVG, and video are not in-app previewable.
    assert_eq!(
        file_preview_capability("archive.zip", Some(1024)),
        PreviewCapability::Unsupported
    );
    assert_eq!(
        file_preview_capability("vector.svg", Some(1024)),
        PreviewCapability::Unsupported
    );
}

#[test]
fn sanitizes_and_soft_wraps_minified_text_safely() {
    let raw = "line1\r\n\tindented\u{202E}hidden\n";
    let clean = sanitize_preview_text(raw);
    assert_eq!(clean.text, "line1\n    indentedhidden\n");

    let minified = "a".repeat(600);
    let wrapped = sanitize_preview_text(&minified);
    assert!(wrapped.line_count >= 3);
    assert!(
        wrapped
            .text
            .lines()
            .all(|line| line.chars().count() <= MAX_DISPLAY_LINE_CHARS)
    );
    // Clipboard copy text preserves tabs and long single lines without soft-wrapping.
    assert_eq!(sanitize_copy_text(raw), "line1\n\tindentedhidden\n");
    assert_eq!(sanitize_copy_text(&minified), minified);
}

#[test]
fn navigates_only_previewable_entries_on_current_page() {
    let entries = vec![
        ReceiveEntry {
            kind: ReceiveEntryKind::Directory,
            node_id: "d1".into(),
            name: "sub".into(),
            canonical_path: "sub".into(),
            size: None,
            modified_at_ms: None,
        },
        file("f1", "a.png", Some(100)),
        file("f2", "archive.zip", Some(100)),
        file("f3", "notes.md", Some(100)),
    ];
    assert_eq!(
        preview_position(&entries, "f1"),
        Some(PreviewPosition { index: 0, total: 2 })
    );
    assert_eq!(
        preview_position(&entries, "f3"),
        Some(PreviewPosition { index: 1, total: 2 })
    );
    assert_eq!(
        adjacent_preview_entry(&entries, "f1", 1).map(|e| e.node_id.as_str()),
        Some("f3")
    );
    assert_eq!(
        adjacent_preview_entry(&entries, "f3", -1).map(|e| e.node_id.as_str()),
        Some("f1")
    );
    assert!(adjacent_preview_entry(&entries, "f1", -1).is_none());
    assert!(adjacent_preview_entry(&entries, "f3", 1).is_none());
}

fn build_webp(chunks: &[(&[u8; 4], &[u8], bool)]) -> Vec<u8> {
    let mut payload = Vec::new();
    payload.extend_from_slice(b"WEBP");
    for (fourcc, body, pad) in chunks {
        payload.extend_from_slice(*fourcc);
        let len = u32::try_from(body.len()).expect("test chunk fits u32");
        payload.extend_from_slice(&len.to_le_bytes());
        payload.extend_from_slice(body);
        if *pad && body.len() % 2 == 1 {
            payload.push(0);
        }
    }
    let mut out = Vec::with_capacity(8 + payload.len());
    out.extend_from_slice(b"RIFF");
    let riff_len = u32::try_from(payload.len()).expect("test RIFF fits u32");
    out.extend_from_slice(&riff_len.to_le_bytes());
    out.extend_from_slice(&payload);
    out
}

fn vp8x_body(width: u32, height: u32, flags: u8) -> [u8; 10] {
    let w = width - 1;
    let h = height - 1;
    [
        flags,
        0,
        0,
        0,
        (w & 0xff) as u8,
        ((w >> 8) & 0xff) as u8,
        ((w >> 16) & 0xff) as u8,
        (h & 0xff) as u8,
        ((h >> 8) & 0xff) as u8,
        ((h >> 16) & 0xff) as u8,
    ]
}

fn vp8_body(width: u16, height: u16, keyframe: bool, extra_len: usize) -> Vec<u8> {
    let mut body = vec![0u8; 10 + extra_len];
    if !keyframe {
        body[0] = 0x01;
    }
    body[3] = 0x9d;
    body[4] = 0x01;
    body[5] = 0x2a;
    body[6..8].copy_from_slice(&(width & 0x3fff).to_le_bytes());
    body[8..10].copy_from_slice(&(height & 0x3fff).to_le_bytes());
    body
}

fn vp8l_body(width: u32, height: u32) -> [u8; 10] {
    let mut body = [0u8; 10];
    body[0] = 0x2f;
    let bits = (width - 1) | ((height - 1) << 14);
    body[1..5].copy_from_slice(&bits.to_le_bytes());
    body
}

#[test]
fn validates_webp_payload_dimensions_and_rejects_crafted_vp8x_bombs() {
    // Crafted 48-byte VP8X(1x1, flags=0) + VP8 (16383x16383) bomb.
    let canvas_tiny = vp8x_body(1, 1, 0);
    let lossy_bomb = vp8_body(16383, 16383, true, 0);
    let crafted = build_webp(&[(b"VP8X", &canvas_tiny, true), (b"VP8 ", &lossy_bomb, true)]);
    assert_eq!(crafted.len(), 48);
    assert_eq!(
        validate_webp_payload_dimensions(&crafted, 1, 1),
        Err("vp8_dimensions_exceed_limit")
    );

    // Smaller inconsistent VP8X vs VP8 dimensions are still rejected.
    let canvas_small = vp8x_body(100, 100, 0);
    let lossy_medium = vp8_body(200, 200, true, 0);
    let mismatched = build_webp(&[
        (b"VP8X", &canvas_small, true),
        (b"VP8 ", &lossy_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&mismatched, 100, 100),
        Err("vp8x_bitstream_dimension_mismatch")
    );

    // Header vs stream mismatch (e.g. TOCTOU across range reads) is rejected.
    let canvas_medium = vp8x_body(200, 200, 0);
    let valid_medium = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&valid_medium, 100, 100),
        Err("header_bitstream_dimension_mismatch")
    );

    // Trailing or leading ANIM/ANMF chunks with cleared anim flag are rejected.
    let dummy_anmf = [0u8; 24];
    let trailing_anmf = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
        (b"ANMF", &dummy_anmf, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&trailing_anmf, 200, 200),
        Err("animated_webp_chunk")
    );

    // Mixed VP8 + VP8L bitstreams and VP8X without bitstream are rejected.
    let lossless_medium = vp8l_body(200, 200);
    let duplicate = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
        (b"VP8L", &lossless_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&duplicate, 200, 200),
        Err("duplicate_bitstream_chunk")
    );

    let vp8x_only = build_webp(&[(b"VP8X", &canvas_medium, true)]);
    assert_eq!(
        validate_webp_payload_dimensions(&vp8x_only, 200, 200),
        Err("missing_bitstream_chunk")
    );

    // Valid extended VP8X + ICCP + ALPH + VP8 + EXIF and unpadded odd-length final VP8 pass.
    let iccp = [0x01; 64];
    let alph = [0x02; 128];
    let exif = [0x03; 32];
    let valid_extended = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"ICCP", &iccp, true),
        (b"ALPH", &alph, true),
        (b"VP8 ", &lossy_medium, true),
        (b"EXIF", &exif, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&valid_extended, 200, 200),
        Ok(())
    );

    let lossy_odd = vp8_body(200, 200, true, 1);
    let odd_unpadded = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_odd, false),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&odd_unpadded, 200, 200),
        Ok(())
    );

    let simple_lossless = build_webp(&[(b"VP8L", &lossless_medium, true)]);
    assert_eq!(
        validate_webp_payload_dimensions(&simple_lossless, 200, 200),
        Ok(())
    );
}

#[test]
fn download_yields_loading_previews_and_preserves_ready_or_failed_ones() {
    assert_eq!(
        download_preview_action(PreviewLoadState::Loading { automatic: true }),
        DownloadPreviewAction::ClearAndCloseOverlay
    );
    assert_eq!(
        download_preview_action(PreviewLoadState::Loading { automatic: false }),
        DownloadPreviewAction::ClearAndCloseOverlay
    );
    assert_eq!(
        download_preview_action(PreviewLoadState::Ready),
        DownloadPreviewAction::Keep
    );
    assert_eq!(
        download_preview_action(PreviewLoadState::Failed {
            source_changed: false
        }),
        DownloadPreviewAction::Keep
    );
    assert_eq!(
        download_preview_action(PreviewLoadState::Failed {
            source_changed: true
        }),
        DownloadPreviewAction::Keep
    );
}

#[test]
fn overlay_dismiss_and_expand_policies_preserve_inline_single_file_previews() {
    assert_eq!(
        preview_overlay_dismiss_action(PreviewOrigin::InlineSingleFile),
        OverlayDismissAction::KeepPreview
    );
    assert_eq!(
        preview_overlay_dismiss_action(PreviewOrigin::ExplorerModal),
        OverlayDismissAction::ClearPreview
    );

    assert!(can_expand_inline_preview(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Ready
    ));
    for (origin, state) in [
        (
            PreviewOrigin::InlineSingleFile,
            PreviewLoadState::Loading { automatic: true },
        ),
        (
            PreviewOrigin::InlineSingleFile,
            PreviewLoadState::Loading { automatic: false },
        ),
        (
            PreviewOrigin::InlineSingleFile,
            PreviewLoadState::Failed {
                source_changed: false,
            },
        ),
        (PreviewOrigin::ExplorerModal, PreviewLoadState::Ready),
    ] {
        assert!(!can_expand_inline_preview(origin, state));
    }
}

#[test]
fn source_drift_clears_only_stale_inline_non_ready_previews() {
    assert!(should_clear_inline_preview_on_source_drift(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Loading { automatic: true },
        true
    ));
    assert!(!should_clear_inline_preview_on_source_drift(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Loading { automatic: true },
        false
    ));
    assert!(should_clear_inline_preview_on_source_drift(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Failed {
            source_changed: false
        },
        false
    ));
    assert!(!should_clear_inline_preview_on_source_drift(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Failed {
            source_changed: true
        },
        true
    ));
    assert!(!should_clear_inline_preview_on_source_drift(
        PreviewOrigin::InlineSingleFile,
        PreviewLoadState::Ready,
        true
    ));
    assert!(!should_clear_inline_preview_on_source_drift(
        PreviewOrigin::ExplorerModal,
        PreviewLoadState::Loading { automatic: false },
        true
    ));
}
