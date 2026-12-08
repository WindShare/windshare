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
