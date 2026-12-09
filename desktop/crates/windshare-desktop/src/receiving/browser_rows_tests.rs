use super::EmptyEntryListState;
use windshare_host::{
    BrowseLoading, Failure, ReceiveEntry, ReceiveEntryKind, ReceivePageError, ReceiveSession,
    ReceiveSessionState,
};

fn base_session() -> ReceiveSession {
    ReceiveSession {
        session_id: "rs:1".into(),
        state: ReceiveSessionState::Connected,
        share_id: "share".into(),
        connectivity: None,
        share_instance: "inst-1".into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: "dir-1".into(),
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
    }
}

fn sample_file() -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: "f1".into(),
        name: "notes.txt".into(),
        canonical_path: "notes.txt".into(),
        size: Some(128),
        modified_at_ms: None,
    }
}

#[test]
fn non_empty_directory_never_uses_empty_list_state() {
    let mut session = base_session();
    session.entries.push(sample_file());
    assert_eq!(EmptyEntryListState::from_session(&session), None);

    session.omitted_count = 3;
    assert_eq!(EmptyEntryListState::from_session(&session), None);
}

#[test]
fn zero_visible_entries_distinguishes_all_omitted_from_truly_empty() {
    let empty = base_session();
    assert_eq!(
        EmptyEntryListState::from_session(&empty),
        Some(EmptyEntryListState::Empty)
    );

    let mut all_omitted = base_session();
    all_omitted.omitted_count = 4;
    assert_eq!(
        EmptyEntryListState::from_session(&all_omitted),
        Some(EmptyEntryListState::AllOmitted(4))
    );
}

#[test]
fn loading_and_page_error_take_precedence_over_omitted_state() {
    let loading = BrowseLoading {
        directory_name: "docs".into(),
        discovered_entries: None,
    };
    let error = ReceivePageError::new(Failure::new("browse_failed", "boom"), true);

    let mut session = base_session();
    session.omitted_count = 2;
    session.page_error = Some(error.clone());
    assert_eq!(
        EmptyEntryListState::from_session(&session),
        Some(EmptyEntryListState::Error(&error))
    );

    session.browse_loading = Some(loading.clone());
    assert_eq!(
        EmptyEntryListState::from_session(&session),
        Some(EmptyEntryListState::Loading(&loading))
    );
}
