use super::{SelectionState, content_path_text, file_icon_for_name, short_folder_name};
use crate::localization::Text;
use windshare_host::{ReceiveContentPath, ReceiveEntry, ReceiveEntryKind, ReceiveTransferKind};
use windshare_ui::{Icon, Tone};

#[test]
fn file_icon_classifies_media_and_generic_files() {
    assert!(matches!(
        file_icon_for_name("sunset.PNG"),
        (Icon::Image, Tone::Peach)
    ));
    assert!(matches!(
        file_icon_for_name("track.flac"),
        (Icon::Music, Tone::Lavender)
    ));
    assert!(matches!(
        file_icon_for_name("archive.tar.gz"),
        (Icon::File, Tone::Blue)
    ));
}

#[test]
fn content_path_maps_all_routes() {
    assert!(matches!(
        content_path_text(ReceiveContentPath::Direct),
        (Text::RouteDirect, Tone::Mint)
    ));
    assert!(matches!(
        content_path_text(ReceiveContentPath::Relay),
        (Text::RouteRelay, Tone::Neutral)
    ));
    assert!(matches!(
        content_path_text(ReceiveContentPath::DirectAndRelay),
        (Text::RouteParallel, Tone::Lavender)
    ));
}

#[test]
fn short_folder_name_extracts_leaf_and_sanitizes() {
    assert_eq!(short_folder_name(r"C:\Users\Alice\Downloads"), "Downloads");
    assert_eq!(short_folder_name("/home/alice/Saved"), "Saved");
}

#[test]
fn selection_state_inherits_ancestors_prunes_descendants_and_tracks_folder_kind() {
    let mut selection = SelectionState::default();
    selection.toggle("photos/2026/a.jpg", ReceiveEntryKind::File);
    assert_eq!(selection.transfer_kind(), Some(ReceiveTransferKind::File));

    // Selecting a parent folder prunes redundant descendants and reports Directory kind.
    selection.toggle("photos", ReceiveEntryKind::Directory);
    assert_eq!(selection.paths(), vec!["photos"]);
    assert_eq!(
        selection.transfer_kind(),
        Some(ReceiveTransferKind::Directory)
    );
    assert!(selection.is_selected("photos/2026/a.jpg"));
    assert!(selection.is_covered_by_ancestor("photos/2026/a.jpg"));
    assert!(!selection.is_selected("photos-extra/b.jpg"));

    // Toggling an ancestor-covered child keeps the parent selection consistent.
    selection.toggle("photos/2026/a.jpg", ReceiveEntryKind::File);
    assert_eq!(selection.paths(), vec!["photos"]);

    let page = vec![
        ReceiveEntry {
            kind: ReceiveEntryKind::Directory,
            node_id: "d1".into(),
            name: "docs".into(),
            canonical_path: "docs".into(),
            size: None,
            modified_at_ms: None,
        },
        ReceiveEntry {
            kind: ReceiveEntryKind::File,
            node_id: "f1".into(),
            name: "readme.md".into(),
            canonical_path: "readme.md".into(),
            size: Some(42),
            modified_at_ms: None,
        },
    ];
    selection.toggle_page(&page);
    assert!(selection.all_page_selected(&page));
    assert_eq!(
        selection.transfer_kind(),
        Some(ReceiveTransferKind::Selection)
    );

    selection.toggle_page(&page);
    assert!(!selection.all_page_selected(&page));
    assert_eq!(selection.paths(), vec!["photos"]);
}
