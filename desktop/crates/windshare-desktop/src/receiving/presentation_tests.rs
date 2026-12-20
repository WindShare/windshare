use super::{ExplorerTransfers, SelectionSummary};
use serde_json::{from_value, json};
use windshare_host::{Model, ReceiveSession, ReceiveTransfer};

fn explorer() -> ReceiveSession {
    from_value(json!({
        "session_id": "session", "share_instance": "share", "state": "connected",
        "entries": [{"kind":"file", "name":"a", "node_id":"a", "canonical_path":"a"}]
    }))
    .unwrap()
}

fn task(id: &str, path: &str, state: &str) -> ReceiveTransfer {
    from_value(json!({
        "operation_id": id, "share_instance": "share", "state": state,
        "name": id, "target_path": path, "destination_root": "folder"
    }))
    .unwrap()
}

#[test]
fn only_the_visible_primary_and_current_page_completions_cover_results() {
    let session = explorer();
    let model = Model {
        receives: vec![
            task("failed", "b", "failed"),
            task("partial", "c", "partial"),
            task("quick", "a", "completed"),
            task("off-page", "d", "completed"),
        ],
        ..Default::default()
    };
    let [failed, partial, quick, off_page] = model.receives.as_slice() else {
        unreachable!()
    };
    let show =
        |summary| ExplorerTransfers::resolve(&model, &session, summary, |_| false, |_| false);
    let normal = show(SelectionSummary::default());
    assert!(normal.shows_results(&[failed, quick]));
    assert!(!normal.shows_results(&[failed, partial, quick]));
    assert!(!normal.shows_results(&[off_page]));

    let selecting = show(SelectionSummary {
        files: 1,
        ..Default::default()
    });
    assert!(selecting.shows_results(&[quick]));
    assert!(!selecting.shows_results(&[failed]));
    assert!(!selecting.shows_results(&[off_page]));
}

#[test]
fn active_task_and_dismissal_do_not_hide_an_unreported_failure() {
    let session = explorer();
    let mut model = Model {
        receives: vec![
            task("failed", "a", "failed"),
            task("busy", "b", "downloading"),
        ],
        ..Default::default()
    };
    let active = ExplorerTransfers::resolve(
        &model,
        &session,
        SelectionSummary::default(),
        |_| false,
        |_| false,
    );
    assert!(!active.shows_results(&[&model.receives[0]]));
    model.receives.pop();
    let dismissed = ExplorerTransfers::resolve(
        &model,
        &session,
        SelectionSummary::default(),
        |id| id == "failed",
        |_| false,
    );
    assert!(!dismissed.shows_results(&[&model.receives[0]]));
}

#[test]
fn only_the_winning_badge_for_a_path_can_cover_a_completion() {
    let session = explorer();
    let mut model = Model {
        receives: vec![task("new", "a", "completed"), task("old", "a", "completed")],
        ..Default::default()
    };
    let selecting = SelectionSummary {
        files: 1,
        ..Default::default()
    };
    let page = ExplorerTransfers::resolve(&model, &session, selecting, |_| false, |_| false);
    assert!(page.shows_results(&[&model.receives[0]]));
    assert!(!page.shows_results(&[&model.receives[1]]));
    model.receives.push(task("busy", "a", "downloading"));
    let page = ExplorerTransfers::resolve(&model, &session, selecting, |_| false, |_| false);
    assert!(!page.shows_results(&[&model.receives[0]]));
}
