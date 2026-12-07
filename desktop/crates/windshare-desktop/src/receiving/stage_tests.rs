use super::{NativeReceiveStage, classify_native_receive_stage};
use windshare_host::{
    Failure, ReceiveEntry, ReceiveEntryKind, ReceivePageError, ReceiveSession, ReceiveSessionState,
};

fn base_session(state: ReceiveSessionState) -> ReceiveSession {
    ReceiveSession {
        session_id: "rs:1".into(),
        state,
        share_id: "share".into(),
        connectivity: None,
        share_instance: String::new(),
        synthetic_root: String::new(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: String::new(),
        page_index: 0,
        page_count: 1,
        root_loaded: false,
        browse_loading: None,
        omitted_count: 0,
        entries: Vec::new(),
        single_file: None,
        single_file_source_changed: false,
        page_error: None,
        error: None,
    }
}

fn sample_file() -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: "f1".into(),
        name: "photo.jpg".into(),
        canonical_path: "photo.jpg".into(),
        size: Some(1024),
        modified_at_ms: None,
    }
}

#[test]
fn reconnecting_before_first_root_load_stays_in_connecting_stage() {
    let session = base_session(ReceiveSessionState::Reconnecting);
    assert_eq!(
        classify_native_receive_stage(Some(&session)),
        NativeReceiveStage::Connecting { reconnecting: true }
    );
}

#[test]
fn reconnecting_after_root_loaded_or_with_page_error_stays_in_explorer() {
    let mut loaded = base_session(ReceiveSessionState::Reconnecting);
    loaded.root_loaded = true;
    assert_eq!(
        classify_native_receive_stage(Some(&loaded)),
        NativeReceiveStage::Explorer
    );

    let mut errored = base_session(ReceiveSessionState::Reconnecting);
    errored.page_error = Some(ReceivePageError::new(
        Failure::new("browse_failed", "boom"),
        true,
    ));
    assert_eq!(
        classify_native_receive_stage(Some(&errored)),
        NativeReceiveStage::Explorer
    );

    let mut single = base_session(ReceiveSessionState::Reconnecting);
    single.single_file = Some(sample_file());
    assert_eq!(
        classify_native_receive_stage(Some(&single)),
        NativeReceiveStage::SingleFile
    );
}

#[test]
fn stopped_session_routes_to_terminal_only_when_empty() {
    let empty_stopped = base_session(ReceiveSessionState::Stopped);
    assert_eq!(
        classify_native_receive_stage(Some(&empty_stopped)),
        NativeReceiveStage::Terminal { stopped: true }
    );

    let mut loaded_stopped = base_session(ReceiveSessionState::Stopped);
    loaded_stopped.entries.push(sample_file());
    assert_eq!(
        classify_native_receive_stage(Some(&loaded_stopped)),
        NativeReceiveStage::Explorer
    );

    let needs_key = base_session(ReceiveSessionState::NeedsKey);
    assert_eq!(
        classify_native_receive_stage(Some(&needs_key)),
        NativeReceiveStage::LinkEntry { needs_key: true }
    );
    assert_eq!(
        classify_native_receive_stage(None),
        NativeReceiveStage::LinkEntry { needs_key: false }
    );
}

#[test]
fn session_can_browse_only_while_connected_or_reconnecting() {
    assert!(base_session(ReceiveSessionState::Connected).can_browse());
    assert!(base_session(ReceiveSessionState::Reconnecting).can_browse());
    assert!(!base_session(ReceiveSessionState::Stopped).can_browse());
    assert!(!base_session(ReceiveSessionState::Failed).can_browse());
    assert!(!base_session(ReceiveSessionState::Connecting).can_browse());
    assert!(!base_session(ReceiveSessionState::NeedsKey).can_browse());
}
