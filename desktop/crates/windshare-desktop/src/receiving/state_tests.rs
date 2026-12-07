use super::{
    EntrySelectionState, EntryTransferBadge, PendingResumeTarget, SelectionState, SelectionSummary,
    content_path_text, file_icon_for_name, host_entry_transfer_badge, short_folder_name,
};
use crate::localization::{Language, Text};
use windshare_host::{
    Model, ReceiveContentPath, ReceiveContinuation, ReceiveEntry, ReceiveEntryKind,
    ReceiveSelection, ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};
use windshare_ui::{Icon, Tone};

fn dir_entry(id: &str, name: &str, canonical_path: &str) -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::Directory,
        node_id: id.into(),
        name: name.into(),
        canonical_path: canonical_path.into(),
        size: None,
        modified_at_ms: None,
    }
}

fn file_entry(id: &str, name: &str, canonical_path: &str) -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: id.into(),
        name: name.into(),
        canonical_path: canonical_path.into(),
        size: Some(128),
        modified_at_ms: None,
    }
}

#[test]
fn file_icon_classifies_media_documents_archives_and_generic_files() {
    assert!(matches!(
        file_icon_for_name("sunset.PNG"),
        (Icon::Image, Tone::Peach)
    ));
    assert!(matches!(
        file_icon_for_name("clip.mkv"),
        (Icon::Video, Tone::Rose)
    ));
    assert!(matches!(
        file_icon_for_name("track.flac"),
        (Icon::Music, Tone::Lavender)
    ));
    assert!(matches!(
        file_icon_for_name("archive.tar.gz"),
        (Icon::Archive, Tone::Peach)
    ));
    assert!(matches!(
        file_icon_for_name("notes.md"),
        (Icon::FileText, Tone::Mint)
    ));
    assert!(matches!(
        file_icon_for_name("payload.bin"),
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
fn selection_state_uses_paths_for_pure_positive_selection_and_prunes_descendants() {
    let mut selection = SelectionState::default();
    let root = vec!["root".to_owned()];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let nested_ancestry = vec!["root".to_owned(), "dir-photos".to_owned()];
    let photo = file_entry("file-a", "a.jpg", "photos/a.jpg");

    selection.toggle(&photo, &nested_ancestry);
    assert_eq!(
        selection.entry_state(&photos, &root),
        EntrySelectionState::Mixed
    );
    let built = selection.build_selection().unwrap();
    assert_eq!(
        built.selection,
        ReceiveSelection::Paths(vec!["photos/a.jpg".into()])
    );
    assert_eq!(built.display_kind, Some(ReceiveTransferKind::File));

    // Toggling a mixed parent folder promotes it to fully Selected and prunes descendants.
    selection.toggle(&photos, &root);
    assert_eq!(
        selection.entry_state(&photos, &root),
        EntrySelectionState::Selected
    );
    assert_eq!(
        selection.entry_state(&photo, &nested_ancestry),
        EntrySelectionState::Selected
    );
    let built = selection.build_selection().unwrap();
    assert_eq!(
        built.selection,
        ReceiveSelection::Paths(vec!["photos".into()])
    );
    assert_eq!(built.display_kind, Some(ReceiveTransferKind::Directory));
}

#[test]
fn selection_state_supports_exclusion_re_inclusion_and_three_state_propagation() {
    let mut selection = SelectionState::default();
    let root = vec!["root".to_owned()];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let photos_ancestry = vec!["root".to_owned(), "dir-photos".to_owned()];
    let raw_dir = dir_entry("dir-raw", "raw", "photos/raw");
    let raw_ancestry = vec![
        "root".to_owned(),
        "dir-photos".to_owned(),
        "dir-raw".to_owned(),
    ];
    let keep_file = file_entry("file-keep", "keep.dng", "photos/raw/keep.dng");
    let big_file = file_entry("file-big", "huge.mov", "photos/huge.mov");

    // Select folder "photos", then exclude "huge.mov" and subdir "raw", then re-include "keep.dng".
    selection.toggle(&photos, &root);
    selection.toggle(&big_file, &photos_ancestry);
    assert_eq!(
        selection.entry_state(&big_file, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&photos, &root),
        EntrySelectionState::Mixed
    );

    selection.toggle(&raw_dir, &photos_ancestry);
    assert_eq!(
        selection.entry_state(&raw_dir, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&keep_file, &raw_ancestry),
        EntrySelectionState::Unselected
    );

    selection.toggle(&keep_file, &raw_ancestry);
    assert_eq!(
        selection.entry_state(&keep_file, &raw_ancestry),
        EntrySelectionState::Selected
    );
    assert_eq!(
        selection.entry_state(&raw_dir, &photos_ancestry),
        EntrySelectionState::Mixed
    );
    assert_eq!(
        selection.summary(),
        SelectionSummary {
            folders: 1,
            files: 1,
            excluded: 2,
            selected_file_bytes: None,
        }
    );

    let built = selection.build_selection().unwrap();
    assert_eq!(
        built.selection,
        ReceiveSelection::Nodes {
            default_selected: false,
            include_directory_ids: vec!["dir-photos".into()],
            include_file_ids: vec!["file-keep".into()],
            exclude_directory_ids: vec!["dir-raw".into()],
            exclude_file_ids: vec!["file-big".into()],
        }
    );

    // Re-checking huge.mov removes its exclusion cleanly; toggling mixed photos selects all cleanly.
    selection.toggle(&big_file, &photos_ancestry);
    assert_eq!(selection.summary().excluded, 1);
    selection.toggle(&photos, &root);
    assert_eq!(
        selection.summary(),
        SelectionSummary {
            folders: 1,
            files: 0,
            excluded: 0,
            selected_file_bytes: None,
        }
    );
    assert_eq!(
        selection.build_selection().unwrap().selection,
        ReceiveSelection::Paths(vec!["photos".into()])
    );
}

#[test]
fn toggle_page_handles_partial_and_inherited_folder_pages() {
    let mut selection = SelectionState::default();
    let root = vec!["root".to_owned()];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let photos_ancestry = vec!["root".to_owned(), "dir-photos".to_owned()];
    let page = vec![
        file_entry("f1", "a.jpg", "photos/a.jpg"),
        file_entry("f2", "b.jpg", "photos/b.jpg"),
    ];

    selection.toggle(&photos, &root);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Selected
    );

    // Toggling page inside an already-selected folder excludes the page items.
    selection.toggle_page(&page, &photos_ancestry);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(selection.summary().excluded, 2);

    // Toggling page again removes those exclusions and restores pure positive selection.
    selection.toggle_page(&page, &photos_ancestry);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Selected
    );
    assert_eq!(selection.summary().excluded, 0);
}

#[test]
fn selection_summary_reports_exact_size_only_for_pure_file_selections() {
    let mut selection = SelectionState::default();
    let root = vec!["root".to_owned()];
    let f1 = file_entry("f1", "a.bin", "a.bin");
    let f2 = file_entry("f2", "b.bin", "b.bin");
    let dir = dir_entry("d1", "sub", "sub");

    selection.select_page(&[f1.clone(), f2.clone()], &root);
    assert_eq!(
        selection.summary(),
        SelectionSummary {
            folders: 0,
            files: 2,
            excluded: 0,
            selected_file_bytes: Some(256),
        }
    );
    // Repeated select_page (Ctrl+A) stays idempotent instead of clearing.
    selection.select_page(&[f1, f2], &root);
    assert_eq!(selection.summary().files, 2);

    // Adding a folder makes total size unknown until recursive discovery.
    selection.toggle(&dir, &root);
    assert_eq!(selection.summary().selected_file_bytes, None);
}

#[test]
fn host_entry_transfer_badge_matches_target_path_and_prioritizes_active_over_paused_and_completed()
{
    let session = ReceiveSession {
        session_id: "rs:1".into(),
        state: ReceiveSessionState::Connected,
        share_id: "share-1".into(),
        connectivity: None,
        share_instance: "inst-a".into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: "root".into(),
        page_index: 0,
        page_count: 1,
        root_loaded: true,
        browse_loading: None,
        omitted_count: 0,
        entries: Vec::new(),
        single_file: None,
        single_file_source_changed: false,
        page_error: None,
        error: None,
    };
    let make =
        |op_id: &str, share: &str, target: &str, state: ReceiveTransferState, can_resume: bool| {
            ReceiveTransfer {
                operation_id: op_id.into(),
                receive_operation_id: String::new(),
                session_id: "rs:1".into(),
                share_instance: share.into(),
                retained: false,
                continuation: ReceiveContinuation::Ready,
                external_running: false,
                attention: String::new(),
                name: "file.bin".into(),
                kind: ReceiveTransferKind::File,
                target_path: target.into(),
                destination: "/tmp/file.bin".into(),
                destination_root: "/tmp".into(),
                destination_adjusted: false,
                created_at_ms: 0,
                state,
                content_path: None,
                discovered_files: 1,
                discovered_bytes: 100,
                published_files: 0,
                published_bytes: 0,
                completed_bytes: 0,
                restart_reusable_bytes: 0,
                bytes_per_second: 0,
                discovery_complete: true,
                counters_exact: true,
                source_omitted_entries: 0,
                has_source_drift: false,
                can_pause: state.is_active(),
                can_resume,
                can_redownload: false,
                can_discard: false,
                can_dismiss: !state.is_active(),
                error: None,
                item_failures: Vec::new(),
                omitted_item_failures: 0,
                name_adjustments_count: 0,
            }
        };

    let model = Model {
        receives: vec![
            make(
                "done-a",
                "inst-a",
                "docs/a.txt",
                ReceiveTransferState::Completed,
                false,
            ),
            make(
                "paused-a",
                "inst-a",
                "docs/a.txt",
                ReceiveTransferState::Paused,
                true,
            ),
            make(
                "paused-nonretry",
                "inst-a",
                "docs/nonretry.txt",
                ReceiveTransferState::Paused,
                false,
            ),
            make(
                "active-b",
                "inst-a",
                "docs/b.txt",
                ReceiveTransferState::Downloading,
                false,
            ),
            make(
                "done-b",
                "inst-a",
                "docs/b.txt",
                ReceiveTransferState::Completed,
                false,
            ),
            make(
                "other-share",
                "inst-other",
                "docs/c.txt",
                ReceiveTransferState::Downloading,
                false,
            ),
        ],
        ..Model::default()
    };

    assert_eq!(
        host_entry_transfer_badge(&model, &session, "docs/a.txt"),
        Some(EntryTransferBadge::Paused {
            operation_id: "paused-a".into()
        })
    );
    assert_eq!(
        host_entry_transfer_badge(&model, &session, "docs/nonretry.txt"),
        None
    );
    assert_eq!(
        host_entry_transfer_badge(&model, &session, "docs/b.txt"),
        Some(EntryTransferBadge::Downloading)
    );
    assert_eq!(
        host_entry_transfer_badge(&model, &session, "docs/c.txt"),
        None
    );
}

#[test]
fn pending_resume_target_clears_when_uncontinuable_or_attention_or_terminal() {
    let base = ReceiveTransfer {
        operation_id: "retained:abc".into(),
        receive_operation_id: "abc".into(),
        session_id: String::new(),
        share_instance: "inst-a".into(),
        retained: true,
        continuation: ReceiveContinuation::ReopenNeeded,
        external_running: false,
        attention: String::new(),
        name: "photos".into(),
        kind: ReceiveTransferKind::Directory,
        target_path: String::new(),
        destination: "/tmp/photos".into(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state: ReceiveTransferState::Paused,
        content_path: None,
        discovered_files: 0,
        discovered_bytes: 0,
        published_files: 12,
        published_bytes: 48_000,
        completed_bytes: 52_096,
        restart_reusable_bytes: 52_096,
        bytes_per_second: 0,
        discovery_complete: false,
        counters_exact: false,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: false,
        can_resume: false,
        can_redownload: false,
        can_discard: true,
        can_dismiss: false,
        error: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        name_adjustments_count: 0,
    };
    let target = PendingResumeTarget::from_transfer(&base, Language::English);

    assert!(target.is_waiting_in(std::slice::from_ref(&base)));

    let mut share_stopped = base.clone();
    share_stopped.continuation = ReceiveContinuation::ShareStopped;
    share_stopped.can_discard = false;
    share_stopped.can_dismiss = true;
    assert!(!target.is_waiting_in(&[share_stopped]));

    let mut source_changed = base.clone();
    source_changed.continuation = ReceiveContinuation::SourceChanged;
    assert!(!target.is_waiting_in(&[source_changed]));

    let mut attention = base.clone();
    attention.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(!target.is_waiting_in(&[attention]));

    let mut external = base.clone();
    external.external_running = true;
    assert!(!target.is_waiting_in(&[external]));

    let mut active = base.clone();
    active.state = ReceiveTransferState::Downloading;
    assert!(!target.is_waiting_in(&[active]));

    let mut completed = base;
    completed.state = ReceiveTransferState::Completed;
    assert!(!target.is_waiting_in(&[completed]));

    assert!(!target.is_waiting_in(&[]));
}
