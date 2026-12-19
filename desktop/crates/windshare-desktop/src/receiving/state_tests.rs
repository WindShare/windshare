use super::{
    EntryTransferBadge, PendingResumeTarget, content_path_text, file_icon_for_name,
    host_entry_transfer_badge, short_folder_name,
};
use crate::localization::{Language, Text};
use windshare_host::{
    Model, ReceiveCleanupScope, ReceiveContentPath, ReceiveContinuation, ReceiveSession,
    ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::{Icon, Tone};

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
    #[cfg(windows)]
    assert_eq!(short_folder_name(r"C:\Users\Alice\Downloads"), "Downloads");
    assert_eq!(short_folder_name("/home/alice/Saved"), "Saved");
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
                attempt: 1,
                started_attempt: 1,
                created_at_ms: 0,
                state,
                content_path: None,
                discovered_files: 1,
                discovered_bytes: 100,
                published_files: 0,
                published_bytes: 0,
                completed_bytes: 0,
                pending_resume_bytes: 0,
                restart_reusable_bytes: 0,
                unverified_bytes: 0,
                checkpoint_progress: windshare_host::ReceiveCheckpointProgress::Unknown,
                discard_prompt: None,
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
                cleanup_error: None,
                cleanup_scope: None,
                item_failures: Vec::new(),
                omitted_item_failures: 0,
                conflict_pages: None,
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
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state: ReceiveTransferState::Paused,
        content_path: None,
        discovered_files: 0,
        discovered_bytes: 0,
        published_files: 12,
        published_bytes: 48_000,
        completed_bytes: 52_096,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 52_096,
        unverified_bytes: 0,
        checkpoint_progress: windshare_host::ReceiveCheckpointProgress::Present,
        discard_prompt: None,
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
        cleanup_error: None,
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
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

    let mut runtime_teardown = base.clone();
    runtime_teardown.cleanup_error = Some(windshare_host::Failure::new(
        "receive_teardown_failed",
        "socket close failed",
    ));
    runtime_teardown.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert!(target.is_waiting_in(&[runtime_teardown]));

    let mut cleanup_failed = base.clone();
    cleanup_failed.cleanup_error = Some(windshare_host::Failure::new(
        "receive_cleanup_failed",
        "timed out",
    ));
    cleanup_failed.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert!(!target.is_waiting_in(&[cleanup_failed]));

    // Unclassified cleanup errors fail closed and clear the waiting guide.
    let mut unclassified_cleanup = base.clone();
    unclassified_cleanup.cleanup_error = Some(windshare_host::Failure::new(
        "receive_cleanup_failed",
        "timed out",
    ));
    assert!(!target.is_waiting_in(&[unclassified_cleanup]));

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
