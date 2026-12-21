use super::{
    buffer::{DisplayChange, Edit, EditEffect, TextBuffer, ValuePolicy},
    navigation::{next_word, previous_word},
    paint::{ScrollRequest, resolve_scroll},
};

const fn effect(display: DisplayChange, value_changed: bool) -> EditEffect {
    EditEffect {
        display,
        value_changed,
    }
}

#[test]
fn unchanged_edits_preserve_content_even_when_the_selection_collapses() {
    let mut buffer = TextBuffer::default();
    assert_eq!(
        buffer.replace(0..0, "a\r\nb\n", Edit::Commit),
        effect(DisplayChange::Text, true)
    );
    assert_eq!(buffer.value(), "a  b ");
    assert_eq!(
        buffer.replace(5..5, "", Edit::Commit),
        effect(DisplayChange::None, false)
    );
    assert_eq!(
        buffer.replace(0..5, "a\r\nb\n", Edit::Commit),
        effect(DisplayChange::None, false)
    );
    buffer.select_all();
    assert_eq!(
        buffer.replace(buffer.selection(), "a  b ", Edit::Commit),
        effect(DisplayChange::Selection, false)
    );
    assert_eq!(buffer.selection(), 5..5);
    buffer.move_cursor(0, false);
    assert_eq!(
        buffer.replace(0..0, "", Edit::Commit),
        effect(DisplayChange::None, false)
    );
}

#[test]
fn preedit_uses_relative_utf16_offsets_and_commits_identical_text_once() {
    let mut buffer = TextBuffer::default();
    buffer.replace(0..0, "😃后", Edit::Commit);
    let preedit = |selection| Edit::Preedit {
        selection_utf16: Some(selection),
    };
    let range = buffer.replacement_range(Some(2..2));
    assert_eq!(
        buffer.replace(range, "你🌏", preedit(1..3)),
        effect(DisplayChange::Text, false)
    );
    assert_eq!(buffer.value(), "😃后");
    assert_eq!(buffer.text(), "😃你🌏后");
    assert_eq!(&buffer.text()[buffer.selection()], "🌏");
    assert_eq!(buffer.utf16_range(buffer.selection()), 3..5);
    let range = buffer.replacement_range(None);
    assert_eq!(
        buffer.replace(range, "你🌏", preedit(2..8)),
        effect(DisplayChange::None, false)
    );
    let range = buffer.replacement_range(None);
    assert_eq!(
        buffer.replace(range, "你🌏", preedit(3..3)),
        effect(DisplayChange::Selection, false)
    );
    let range = buffer.replacement_range(None);
    assert_eq!(
        buffer.replace(range, "你🌏", Edit::Commit),
        effect(DisplayChange::Mark, true)
    );
    assert_eq!(buffer.value(), "😃你🌏后");
    assert!(buffer.marked().is_none());
    assert!(buffer.unmark().is_none());
    assert_eq!(buffer.utf16_range(buffer.selection()), 5..5);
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
fn word_navigation_shares_url_stops_and_skips_whitespace_directionally() {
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

    assert_eq!(next_word("foo bar", 0), 3);
    assert_eq!(previous_word("foo bar", 7), 4);
    assert_eq!(previous_word("hello   world  ", 15), 8);
    assert_eq!(previous_word("hello   world  ", 8), 0);
    assert_eq!(next_word("  hello   world", 0), 7);
    assert_eq!(next_word("  hello   world", 7), 15);
}

#[test]
fn cancelled_preedit_restores_the_replaced_selection_and_committed_value() {
    let mut buffer = TextBuffer::default();
    buffer.replace(0..0, "a🌏b", Edit::Commit);
    for explicit in [false, true] {
        buffer.set_selection_utf16(1..3);
        for candidate in ["n", "ni", "你"] {
            let update = buffer.native_edit(
                None,
                candidate,
                Edit::Preedit {
                    selection_utf16: None,
                },
            );
            assert_eq!(update, effect(DisplayChange::Text, false));
            assert_eq!(buffer.value(), "a🌏b");
        }
        let cancel = buffer.native_edit(explicit.then_some(1..2), "", Edit::Commit);
        assert_eq!(cancel, effect(DisplayChange::Text, false));
        assert_eq!(buffer.text(), "a🌏b");
        assert_eq!(buffer.utf16_range(buffer.selection()), 1..3);
        assert!(buffer.marked().is_none());
    }
    assert!(buffer.native_edit(None, "", Edit::Commit).value_changed);
    assert_eq!(buffer.value(), "ab");
}

#[test]
fn composition_ends_once_and_only_net_value_changes_reach_forms() {
    let mut buffer = TextBuffer::default();
    let candidate = || Edit::Preedit {
        selection_utf16: None,
    };
    buffer.replace(0..0, "a", Edit::Commit);
    buffer.native_edit(None, "n", candidate());
    assert_eq!(
        buffer.native_edit(None, "", candidate()),
        effect(DisplayChange::Text, false)
    );
    assert_eq!(buffer.text(), "a");
    buffer.native_edit(None, "你", candidate());
    assert_eq!(buffer.unmark(), Some(effect(DisplayChange::Mark, true)));
    assert_eq!(buffer.value(), "a你");
    buffer.select_all();
    buffer.native_edit(None, "ni", candidate());
    assert_eq!(
        buffer.native_edit(None, "a你", Edit::Commit),
        effect(DisplayChange::Text, false)
    );
    buffer.native_edit(None, "x", candidate());
    assert!(
        buffer
            .replace(0..buffer.text().len(), "", Edit::Commit)
            .value_changed
    );
    assert_eq!(buffer.value(), "");
    assert!(buffer.marked().is_none());
}

#[test]
fn trimmed_values_follow_the_submitted_text_while_preserving_edit_coordinates() {
    let mut buffer = TextBuffer::default();
    buffer.policy = ValuePolicy::Trimmed;
    let link = "https://example.org/s/ID";
    buffer.replace(0..0, link, Edit::Commit);
    buffer.select_all();
    let paste = buffer.replace(buffer.selection(), &format!(" {link}\r\n"), Edit::Commit);
    assert_eq!(paste, effect(DisplayChange::Text, false));
    assert_eq!(buffer.value(), link);
    assert_eq!(buffer.cursor(), buffer.text().len());
    buffer.native_edit(
        None,
        " ",
        Edit::Preedit {
            selection_utf16: None,
        },
    );
    assert!(!buffer.unmark().unwrap().value_changed);
    assert!(buffer.replace(2..2, " ", Edit::Commit).value_changed);
    assert_eq!(buffer.value(), "h ttps://example.org/s/ID");
}

#[test]
fn trimmed_edits_match_full_value_comparison_at_each_boundary() {
    let mut buffer = TextBuffer::default();
    buffer.policy = ValuePolicy::Trimmed;
    for original in ["", "  ", "a", " a b ", "\u{3000}中 a"] {
        for (start, _) in original.char_indices().chain([(original.len(), ' ')]) {
            for end in (start..=original.len()).filter(|&i| original.is_char_boundary(i)) {
                for inserted in ["", " ", " a", "b ", "中", "  a b"] {
                    buffer.replace(0..buffer.text().len(), original, Edit::Commit);
                    let change = buffer.replace(start..end, inserted, Edit::Commit);
                    assert_eq!(
                        change.value_changed,
                        original.trim() != buffer.text().trim(),
                        "{original:?} {start}..{end} {inserted:?}"
                    );
                }
            }
        }
    }
}

#[test]
fn word_edits_stop_between_han_and_version_numbers_in_both_directions() {
    let name = "2026年12月设计素材v2";
    let version = name.len() - 2;
    assert_eq!(previous_word(name, name.len()), version);
    assert_eq!(next_word(name, version), name.len());
    assert_eq!(previous_word(name, version), "2026年12月设计素".len());
    assert_eq!(next_word(name, 0), "2026".len());
    for text in [
        name,
        "abc def了",
        "🌏.文件_v2",
        "e\u{301}cole版本3",
        "example.com/a-b",
    ] {
        let mut cursor = 0;
        while cursor < text.len() {
            let end = next_word(text, cursor);
            assert!(end > cursor);
            assert_eq!(
                previous_word(text, end),
                cursor + text[cursor..].len() - text[cursor..].trim_start().len()
            );
            cursor = end;
        }
    }
}
