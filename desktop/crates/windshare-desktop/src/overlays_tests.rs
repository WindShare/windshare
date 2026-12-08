use super::remove_non_top_matching;

#[derive(Clone, Debug, PartialEq, Eq)]
struct Frame {
    kind: &'static str,
    return_focus: Option<&'static str>,
}

fn frame(kind: &'static str, return_focus: Option<&'static str>) -> Frame {
    Frame { kind, return_focus }
}

#[test]
fn remove_non_top_matching_leaves_top_frame_for_standard_close_path() {
    let mut stack = vec![
        frame("detail", Some("root")),
        frame("preview", Some("detail-btn")),
    ];

    let removed = remove_non_top_matching(
        &mut stack,
        |item| item.kind == "preview",
        |dropped, upper| upper.return_focus = dropped.return_focus,
    );

    assert_eq!(removed, 0);
    assert_eq!(
        stack,
        vec![
            frame("detail", Some("root")),
            frame("preview", Some("detail-btn")),
        ]
    );
}

#[test]
fn remove_non_top_matching_splices_buried_preview_and_forwards_return_focus() {
    let mut stack = vec![
        frame("detail", Some("root")),
        frame("preview", Some("detail-btn")),
        frame("help", Some("preview-btn")),
    ];

    let removed = remove_non_top_matching(
        &mut stack,
        |item| item.kind == "preview",
        |dropped, upper| upper.return_focus = dropped.return_focus,
    );

    assert_eq!(removed, 1);
    assert_eq!(
        stack,
        vec![
            frame("detail", Some("root")),
            frame("help", Some("detail-btn")),
        ]
    );
}

#[test]
fn remove_non_top_matching_chains_return_focus_across_adjacent_buried_frames() {
    let mut stack = vec![
        frame("preview", Some("explorer-row")),
        frame("preview", Some("preview-1")),
        frame("account", Some("preview-2")),
    ];

    let removed = remove_non_top_matching(
        &mut stack,
        |item| item.kind == "preview",
        |dropped, upper| upper.return_focus = dropped.return_focus,
    );

    assert_eq!(removed, 2);
    assert_eq!(stack, vec![frame("account", Some("explorer-row"))]);
}
