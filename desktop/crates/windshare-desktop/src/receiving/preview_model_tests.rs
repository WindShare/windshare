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
fn display_and_clipboard_share_normalization_but_not_layout() {
    let raw = "line1\r\n\tindented\u{202E}hidden\u{0007}\rend";
    let preview = prepare_preview_text(raw, false);
    assert_eq!(preview.extent, TextPreviewExtent::Complete);
    assert_eq!(preview.display.as_ref(), "line1\n    indentedhidden\nend");
    assert_eq!(preview.clipboard, "line1\n\tindentedhidden\nend");

    let prefix = prepare_preview_text(raw, true);
    assert_eq!(prefix.extent, TextPreviewExtent::SourceTruncated);
    assert_eq!(prefix.display, preview.display);
    assert_eq!(prefix.clipboard, preview.clipboard);
}

#[test]
fn tab_expansion_preserves_all_loaded_rows_even_when_the_file_continues() {
    let row = "1\t2\n";
    let raw = row.repeat(MAX_RENDERED_TEXT_BYTES / row.len());
    let full = prepare_preview_text(&raw, false);
    let prefix = prepare_preview_text(&raw, true);

    let displayed_row = "1    2\n";
    let rows = MAX_RENDERED_TEXT_BYTES / displayed_row.len();
    assert_eq!(full.extent, TextPreviewExtent::DisplayTruncated);
    assert_eq!(full.clipboard, raw);
    assert_eq!(
        full.display.as_ref(),
        format!("{}1", displayed_row.repeat(rows))
    );
    assert_eq!(prefix.extent, TextPreviewExtent::SourceTruncated);
    assert_eq!(prefix.display, full.display);
    assert_eq!(prefix.clipboard.len(), raw.len());
    assert_eq!(prefix.clipboard, raw);
}

#[test]
fn soft_breaks_preserve_all_loaded_json_text() {
    let value = "x".repeat(MAX_RENDERED_TEXT_BYTES - 2);
    let json = format!("\"{value}\"");
    let preview = prepare_preview_text(&json, false);
    assert_eq!(preview.extent, TextPreviewExtent::DisplayTruncated);
    assert_eq!(preview.clipboard, json);
    assert_eq!(preview.display.len(), MAX_RENDERED_TEXT_BYTES);
    assert!(
        preview
            .display
            .lines()
            .all(|line| line.len() <= MAX_DISPLAY_LINE_CHARS)
    );

    let prefix = prepare_preview_text(&json, true);
    assert_eq!(prefix.extent, TextPreviewExtent::SourceTruncated);
    assert_eq!(prefix.clipboard.len(), json.len());
    assert_eq!(prefix.clipboard, json);
}

#[test]
fn render_budget_never_splits_a_tab_wrap_or_utf8_character() {
    let line = "a".repeat(MAX_DISPLAY_LINE_CHARS - 2);
    let tab = format!("{line}\t");
    let expanded = format!("{line}  \n  ");
    let partial = render_preview_text(&tab, expanded.len() - 1);
    assert!(partial.truncated);
    assert_eq!(partial.text, line);
    let exact = render_preview_text(&tab, expanded.len());
    assert!(!exact.truncated);
    assert_eq!(exact.text, expanded);

    let line = "a".repeat(MAX_DISPLAY_LINE_CHARS);
    let emoji = format!("{line}🍂");
    let partial = render_preview_text(&emoji, emoji.len());
    assert!(partial.truncated);
    assert_eq!(partial.text, line);
    let exact = render_preview_text(&emoji, emoji.len() + 1);
    assert!(!exact.truncated);
    assert_eq!(exact.text, format!("{line}\n🍂"));

    let partial = render_preview_text("中\t🍂", 10);
    assert!(partial.truncated);
    assert_eq!(partial.text, "中    ");
}

#[test]
fn exact_display_limit_and_filtered_tail_are_not_truncation() {
    let raw = "abc\n".repeat(MAX_RENDERED_TEXT_BYTES / 4);
    let preview = prepare_preview_text(&raw, false);
    assert_eq!(preview.extent, TextPreviewExtent::Complete);
    assert_eq!(preview.display.as_ref(), raw);
    assert_eq!(preview.clipboard, raw);

    let cleaned = prepare_preview_text("abc\n\u{2066}", false);
    assert_eq!(cleaned.extent, TextPreviewExtent::Complete);
    assert_eq!(cleaned.clipboard, "abc\n");
    let empty = prepare_preview_text("", false);
    assert_eq!(empty.extent, TextPreviewExtent::Complete);
    assert!(empty.clipboard.is_empty() && empty.display.is_empty());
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
