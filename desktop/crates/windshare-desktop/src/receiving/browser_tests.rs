use super::{resolve_rendered_entry, resolve_rendered_page};
use windshare_host::{
    BrowseLoading, ReceiveEntry, ReceiveEntryKind, ReceiveSession, ReceiveSessionState,
};

fn file_entry(id: &str, name: &str) -> ReceiveEntry {
    ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: id.into(),
        name: name.into(),
        canonical_path: name.into(),
        size: Some(64),
        modified_at_ms: None,
    }
}

fn explorer_session(
    session_id: &str,
    directory: &str,
    page_index: u32,
    entries: Vec<ReceiveEntry>,
) -> ReceiveSession {
    ReceiveSession {
        session_id: session_id.into(),
        state: ReceiveSessionState::Connected,
        share_id: "share".into(),
        connectivity: None,
        share_instance: "inst-1".into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: directory.into(),
        page_index,
        page_count: 2,
        root_loaded: true,
        browse_loading: None,
        omitted_count: 0,
        entries,
        single_file: None,
        single_file_source_changed: false,
        page_error: None,
        error: None,
    }
}

#[test]
fn resolve_rendered_entry_keeps_visually_clicked_item_when_same_page_refreshes_and_reorders() {
    let alpha = file_entry("f-alpha", "alpha.pdf");
    let beta = file_entry("f-beta", "beta.pdf");
    let rendered = explorer_session("rs:1", "dir-docs", 0, vec![alpha.clone(), beta.clone()]);
    let refreshed = explorer_session("rs:1", "dir-docs", 0, vec![beta, alpha.clone()]);

    assert_eq!(
        resolve_rendered_entry(&rendered, &refreshed, 0),
        Some(&alpha)
    );
    assert_eq!(resolve_rendered_entry(&rendered, &refreshed, 2), None);
}

#[test]
fn resolve_rendered_page_allows_in_flight_inline_loading_on_same_page() {
    let alpha = file_entry("f-alpha", "alpha.pdf");
    let rendered = explorer_session("rs:1", "dir-docs", 0, vec![alpha.clone()]);
    let mut loading = rendered.clone();
    loading.browse_loading = Some(BrowseLoading {
        directory_name: "sub".into(),
        discovered_entries: None,
    });

    assert!(resolve_rendered_page(&rendered, &loading).is_some());
    assert_eq!(resolve_rendered_entry(&rendered, &loading, 0), Some(&alpha));
}

#[test]
fn resolve_rendered_page_and_entry_reject_stale_session_directory_or_page() {
    let alpha = file_entry("f-alpha", "alpha.pdf");
    let rendered = explorer_session("rs:1", "dir-docs", 0, vec![alpha.clone()]);

    let other_session = explorer_session("rs:2", "dir-docs", 0, vec![alpha.clone()]);
    assert!(resolve_rendered_page(&rendered, &other_session).is_none());
    assert!(resolve_rendered_entry(&rendered, &other_session, 0).is_none());

    let other_dir = explorer_session("rs:1", "dir-photos", 0, vec![alpha.clone()]);
    assert!(resolve_rendered_page(&rendered, &other_dir).is_none());
    assert!(resolve_rendered_entry(&rendered, &other_dir, 0).is_none());

    let next_page = explorer_session("rs:1", "dir-docs", 1, vec![alpha]);
    assert!(resolve_rendered_page(&rendered, &next_page).is_none());
    assert!(resolve_rendered_entry(&rendered, &next_page, 0).is_none());
}
