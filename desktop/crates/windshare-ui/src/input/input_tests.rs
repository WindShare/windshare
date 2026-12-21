use super::{
    navigation::{next_word, previous_word},
    paint::{ScrollRequest, resolve_scroll},
    sanitize_single_line,
};

#[test]
fn sanitize_single_line_replaces_newlines_and_preserves_plain_text() {
    assert_eq!(
        sanitize_single_line("https://windshare.top/abc#key".into()),
        "https://windshare.top/abc#key"
    );
    assert_eq!(
        sanitize_single_line("line1\r\nline2\n".into()),
        "line1  line2 "
    );
}

#[test]
fn resolve_scroll_resets_to_zero_when_deleted_text_fits_viewport() {
    // Reproduces backspacing a previously scrolled long URL down to a short suffix:
    // scroll must never stay latched to the caret and hide remaining text off-left.
    let after_delete = resolve_scroll(320., 40., 40., 454., ScrollRequest::RevealContext);
    assert_eq!(after_delete, 0.);
}

#[test]
fn resolve_scroll_pulls_text_right_when_backspacing_end_of_long_value() {
    // Viewport usable width = 454 - 2 = 452.
    // Content shrinks from 600 -> 560 with caret at end: max_scroll drops from 148 -> 108.
    let scroll = resolve_scroll(148., 560., 560., 454., ScrollRequest::RevealContext);
    assert_eq!(scroll, 108.);
}

#[test]
fn resolve_scroll_tracks_typing_at_end_without_trailing_whitespace() {
    // Content grows from 500 -> 508 with caret at end: scroll advances by 8px to max_scroll.
    let scroll = resolve_scroll(48., 508., 508., 454., ScrollRequest::RevealContext);
    assert_eq!(scroll, 56.);
}

#[test]
fn resolve_scroll_reveals_left_context_when_editing_or_moving_left() {
    // Long URL (900px) scrolled to 300px; caret moves near left edge (310 < 300 + 16).
    // Reveal margin is min(452 * 0.25, 96) = 96px -> scroll pulls left to 214px.
    let scroll = resolve_scroll(300., 310., 900., 454., ScrollRequest::RevealContext);
    assert_eq!(scroll, 214.);
}

#[test]
fn resolve_scroll_reveals_right_context_when_moving_right_mid_text() {
    // Long URL (900px) at scroll 0; caret moves near right edge (445 > 452 - 16).
    // Reveals 96px ahead -> scroll = 445 - 452 + 96 = 89px.
    let scroll = resolve_scroll(0., 445., 900., 454., ScrollRequest::RevealContext);
    assert_eq!(scroll, 89.);
}

#[test]
fn resolve_scroll_minimal_mode_does_not_jump_under_pointer_click() {
    // Clicking near the left visible edge (305 when scroll is 300) must stay put.
    let scroll = resolve_scroll(300., 305., 900., 454., ScrollRequest::Minimal);
    assert_eq!(scroll, 300.);

    // Dragging past the left edge scrolls minimally without jumping ahead of the pointer.
    let dragged = resolve_scroll(300., 280., 900., 454., ScrollRequest::Minimal);
    assert_eq!(dragged, 280.);
}

#[test]
fn resolve_scroll_relaxes_when_viewport_widens_and_guards_zero_width() {
    // Widening viewport from 454 to 700 relaxes max_scroll from 248 to 202 (900 - 698).
    let widened = resolve_scroll(400., 700., 900., 700., ScrollRequest::Minimal);
    assert_eq!(widened, 202.);

    // Degenerate zero-width frame must never latch scroll to caret.
    let collapsed = resolve_scroll(0., 120., 120., 0., ScrollRequest::RevealContext);
    assert_eq!(collapsed, 0.);
}

#[test]
fn word_navigation_handles_urls_and_whitespace_symmetrically() {
    let url = "https://windshare-main.d2ee.de";
    let mut stops = vec![url.len()];
    let mut cursor = url.len();
    while cursor > 0 {
        cursor = previous_word(url, cursor);
        stops.push(cursor);
    }
    stops.reverse();
    let segments: Vec<&str> = stops
        .windows(2)
        .map(|pair| &url[pair[0]..pair[1]])
        .collect();
    assert_eq!(
        segments,
        vec![
            "https",
            "://",
            "windshare",
            "-",
            "main",
            ".",
            "d2ee",
            ".",
            "de"
        ]
    );

    let mut forward = vec![0];
    let mut pos = 0;
    while pos < url.len() {
        pos = next_word(url, pos);
        forward.push(pos);
    }
    assert_eq!(forward, stops);

    assert_eq!(previous_word("hello   world  ", 15), 8);
    assert_eq!(previous_word("hello   world  ", 8), 0);
    assert_eq!(next_word("  hello   world", 0), 7);
    assert_eq!(next_word("  hello   world", 7), 15);
}
