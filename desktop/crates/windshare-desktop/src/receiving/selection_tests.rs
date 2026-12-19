use super::{
    DescendantCounts, EntrySelectionState, MAX_SELECTION_RULE_OVERRIDES, SelectionLimitExceeded,
    SelectionState, SelectionSummary,
};
use std::collections::HashMap;
use windshare_host::{ReceiveEntry, ReceiveEntryKind, ReceiveSelection, ReceiveTransferKind};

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

fn assert_descendant_counts_match_oracle(selection: &SelectionState) {
    let mut expected: HashMap<String, DescendantCounts> = HashMap::new();
    for rule in selection
        .directories
        .values()
        .chain(selection.files.values())
    {
        for ancestor_id in &rule.parent_ancestry {
            assert_ne!(ancestor_id, &rule.node_id);
            let entry = expected.entry(ancestor_id.clone()).or_default();
            if rule.selected {
                entry.selected += 1;
            } else {
                entry.unselected += 1;
            }
        }
    }
    assert_eq!(selection.descendant_counts, expected);
}

#[test]
fn checked_selection_revisions_track_changes_even_when_the_same_file_is_reselected() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let page = [file_entry("one", "a.jpg", "a.jpg")];
    selection.select_page(&page, &root).unwrap();
    let initial = selection.build_selection().unwrap();
    let revision = selection.revision();

    selection.select_page(&page, &root).unwrap();
    assert_eq!(selection.revision(), revision);
    selection.clear();
    let cleared = selection.revision();
    assert_ne!(cleared, revision);
    selection.clear();
    assert_eq!(selection.revision(), cleared);
    selection.toggle(&page[0], &root).unwrap();
    assert_eq!(initial, selection.build_selection().unwrap());
    assert_ne!(selection.revision(), cleared);
    assert_ne!(selection.revision(), revision);
}

#[test]
fn selection_state_uses_paths_for_pure_positive_selection_and_prunes_descendants() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let nested_ancestry = ["root", "dir-photos"];
    let photo = file_entry("file-a", "a.jpg", "photos/a.jpg");

    selection.toggle(&photo, &nested_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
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
    selection.toggle(&photos, &root).unwrap();
    assert_descendant_counts_match_oracle(&selection);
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
    let root = ["root"];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let photos_ancestry = ["root", "dir-photos"];
    let raw_dir = dir_entry("dir-raw", "raw", "photos/raw");
    let raw_ancestry = ["root", "dir-photos", "dir-raw"];
    let keep_file = file_entry("file-keep", "keep.dng", "photos/raw/keep.dng");
    let big_file = file_entry("file-big", "huge.mov", "photos/huge.mov");

    // Select folder "photos", then exclude "huge.mov" and subdir "raw", then re-include "keep.dng".
    selection.toggle(&photos, &root).unwrap();
    selection.toggle(&big_file, &photos_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&big_file, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&photos, &root),
        EntrySelectionState::Mixed
    );

    selection.toggle(&raw_dir, &photos_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&raw_dir, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&keep_file, &raw_ancestry),
        EntrySelectionState::Unselected
    );

    selection.toggle(&keep_file, &raw_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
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
    selection.toggle(&big_file, &photos_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().excluded, 1);

    selection.toggle(&photos, &root).unwrap();
    assert_descendant_counts_match_oracle(&selection);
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

    // Deselecting photos clears every rule and removes all ancestor counters.
    selection.toggle(&photos, &root).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert!(selection.is_empty());
    assert!(selection.descendant_counts.is_empty());
}

#[test]
fn toggle_page_handles_partial_and_inherited_folder_pages() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let photos_ancestry = ["root", "dir-photos"];
    let page = vec![
        file_entry("f1", "a.jpg", "photos/a.jpg"),
        file_entry("f2", "b.jpg", "photos/b.jpg"),
    ];

    selection.toggle(&photos, &root).unwrap();
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Selected
    );

    // Toggling page inside an already-selected folder excludes the page items.
    selection.toggle_page(&page, &photos_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(selection.summary().excluded, 2);

    // Toggling page again removes those exclusions and restores pure positive selection.
    selection.toggle_page(&page, &photos_ancestry).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Selected
    );
    assert_eq!(selection.summary().excluded, 0);
}

#[test]
fn selection_summary_reports_exact_size_only_for_pure_file_selections() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let f1 = file_entry("f1", "a.bin", "a.bin");
    let f2 = file_entry("f2", "b.bin", "b.bin");
    let dir = dir_entry("d1", "sub", "sub");

    selection
        .select_page(&[f1.clone(), f2.clone()], &root)
        .unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.summary(),
        SelectionSummary {
            folders: 0,
            files: 2,
            excluded: 0,
            selected_file_bytes: Some(256),
        }
    );
    // Repeated select_page (Ctrl+A) stays idempotent instead of clearing or double-counting.
    selection.select_page(&[f1, f2], &root).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().files, 2);

    // Adding a folder makes total size unknown until recursive discovery.
    selection.toggle(&dir, &root).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().selected_file_bytes, None);
}

#[test]
fn duplicate_and_self_ancestry_entries_do_not_corrupt_counters_or_mixed_state() {
    let mut selection = SelectionState::default();
    let folder = dir_entry("dir-a", "a", "a");
    let malformed = ["root", "root", "dir-a"];

    selection.toggle(&folder, &malformed).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&folder, &["root"]),
        EntrySelectionState::Selected
    );

    selection.toggle(&folder, &malformed).unwrap();
    assert_descendant_counts_match_oracle(&selection);
    assert!(selection.descendant_counts.is_empty());
}

fn selection_with_bulk_files(count: usize) -> SelectionState {
    let mut selection = SelectionState::default();
    let bulk_ancestry = ["root", "dir-bulk"];
    for index in 0..count {
        let entry = file_entry(
            &format!("f-{index}"),
            &format!("{index}.bin"),
            &format!("bulk/{index}.bin"),
        );
        selection.toggle(&entry, &bulk_ancestry).unwrap();
    }
    selection
}

#[test]
fn rule_limit_rejection_preserves_counters_and_parent_pruning_frees_slots() {
    let mut selection = selection_with_bulk_files(MAX_SELECTION_RULE_OVERRIDES);
    let root = ["root"];
    let parent = dir_entry("dir-bulk", "bulk", "bulk");
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&parent, &root),
        EntrySelectionState::Mixed
    );

    let revision = selection.revision();
    let overflow = file_entry("f-overflow", "extra.bin", "other/extra.bin");
    assert_eq!(
        selection.toggle(&overflow, &["root", "dir-other"]),
        Err(SelectionLimitExceeded {
            required_rules: MAX_SELECTION_RULE_OVERRIDES + 1,
            target_selected: true,
        })
    );
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_descendant_counts_match_oracle(&selection);

    assert_eq!(selection.revision(), revision);
    // Promoting the parent folder prunes all 4,096 child overrides first, freeing space for itself.
    selection.toggle(&parent, &root).unwrap();
    assert_eq!(selection.explicit_rule_count(), 1);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&parent, &root),
        EntrySelectionState::Selected
    );
}

#[test]
fn page_overflow_keeps_the_entire_selection_for_header_and_shortcut() {
    let mut selection = selection_with_bulk_files(MAX_SELECTION_RULE_OVERRIDES - 6);
    let page: Vec<_> = (0..20)
        .map(|i| {
            file_entry(
                &format!("other-{i}"),
                &format!("{i}"),
                &format!("other/{i}"),
            )
        })
        .collect();
    let ancestry = ["root", "dir-other"];
    let before = selection.build_selection();
    let overflow = Err(SelectionLimitExceeded {
        required_rules: MAX_SELECTION_RULE_OVERRIDES + 14,
        target_selected: true,
    });

    assert_eq!(selection.toggle_page(&page, &ancestry), overflow);
    assert_eq!(selection.build_selection(), before);
    assert_eq!(selection.select_page(&page, &ancestry), overflow);
    assert_eq!(selection.build_selection(), before);
    assert_descendant_counts_match_oracle(&selection);

    // At the exact limit, selecting an already included page must still succeed.
    selection.select_page(&page[..6], &ancestry).unwrap();
    selection.select_page(&page[..6], &ancestry).unwrap();
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    selection.toggle_page(&page[..6], &ancestry).unwrap();
    assert_eq!(selection.build_selection(), before);
    assert_descendant_counts_match_oracle(&selection);
}

#[test]
fn excluding_an_inherited_page_cannot_leave_partial_exclusions() {
    let mut selection = selection_with_bulk_files(MAX_SELECTION_RULE_OVERRIDES - 2);
    let folder = dir_entry("photos", "photos", "photos");
    selection.toggle(&folder, &["root"]).unwrap();
    let ancestry = ["root", "photos"];
    let page = [
        file_entry("a", "a.jpg", "photos/a.jpg"),
        file_entry("b", "b.jpg", "photos/b.jpg"),
    ];
    let before = selection.build_selection();

    assert_eq!(
        selection.toggle_page(&page, &ancestry),
        Err(SelectionLimitExceeded {
            required_rules: MAX_SELECTION_RULE_OVERRIDES + 1,
            target_selected: false,
        })
    );
    assert_eq!(
        selection.page_state(&page, &ancestry),
        EntrySelectionState::Selected
    );
    assert_eq!(selection.build_selection(), before);
    assert_descendant_counts_match_oracle(&selection);

    selection.toggle(&page[0], &ancestry).unwrap();
    assert_eq!(selection.summary().excluded, 1);
    assert!(selection.toggle(&page[1], &ancestry).is_err());
    selection.select_page(&page, &ancestry).unwrap();
    assert_eq!(selection.build_selection(), before);
    assert_descendant_counts_match_oracle(&selection);
}

#[test]
fn page_limit_accounts_for_folder_pruning_regardless_of_sibling_order() {
    let mut selection = selection_with_bulk_files(MAX_SELECTION_RULE_OVERRIDES - 2);
    let folder = dir_entry("photos", "photos", "photos");
    let hidden = file_entry("hidden", "a.jpg", "photos/a.jpg");
    let root = ["root"];
    let photos = ["root", "photos"];
    selection.toggle(&folder, &root).unwrap();
    selection.toggle(&hidden, &photos).unwrap();
    let before = selection.build_selection();
    let first = dir_entry("first", "first", "first");
    let second = dir_entry("second", "second", "second");
    let third = dir_entry("third", "third", "third");

    // Even if the mixed folder is processed first, rejection must preserve its child exclusion.
    let too_many = [folder.clone(), second.clone(), third];
    assert_eq!(
        selection.select_page(&too_many, &root),
        Err(SelectionLimitExceeded {
            required_rules: MAX_SELECTION_RULE_OVERRIDES + 1,
            target_selected: true,
        })
    );
    assert_eq!(selection.build_selection(), before);
    assert_descendant_counts_match_oracle(&selection);

    // The last sibling frees precisely the slot needed by the first.
    let page = [first, folder.clone()];
    selection.toggle_page(&page, &root).unwrap();
    assert_eq!(
        selection.page_state(&page, &root),
        EntrySelectionState::Selected
    );
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_eq!(selection.summary().excluded, 0);
    assert_descendant_counts_match_oracle(&selection);

    // Put the mixed folder first and use the shortcut instead of the header.
    selection.toggle(&page[0], &root).unwrap();
    selection.toggle(&hidden, &photos).unwrap();
    assert_eq!(selection.build_selection(), before);
    let page = [folder, second];
    selection.select_page(&page, &root).unwrap();
    assert_eq!(
        selection.page_state(&page, &root),
        EntrySelectionState::Selected
    );
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_descendant_counts_match_oracle(&selection);
}

#[test]
fn resolve_page_matches_single_entry_and_page_state_including_empty_fast_path() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let dirs: Vec<ReceiveEntry> = (0..256)
        .map(|i| dir_entry(&format!("dir-{i}"), &format!("d{i}"), &format!("d{i}")))
        .collect();

    let empty_view = selection.resolve_page(&dirs, &root);
    assert_eq!(empty_view.page_state(), EntrySelectionState::Unselected);
    assert_eq!(empty_view.entries, Vec::new());
    assert_eq!(empty_view.entry_state(0), EntrySelectionState::Unselected);
    assert_eq!(empty_view.entry_state(255), EntrySelectionState::Unselected);

    // Populate maximum overrides across nested paths under two folders on the page.
    let nested_a = ["root", "dir-10", "sub-a", "sub-b"];
    let nested_b = ["root", "dir-200", "sub-c"];
    for i in 0..2_048 {
        let f_a = file_entry(
            &format!("fa-{i}"),
            &format!("a{i}.dat"),
            &format!("d10/sub-a/sub-b/a{i}.dat"),
        );
        let f_b = file_entry(
            &format!("fb-{i}"),
            &format!("b{i}.dat"),
            &format!("d200/sub-c/b{i}.dat"),
        );
        selection.toggle(&f_a, &nested_a).unwrap();
        selection.toggle(&f_b, &nested_b).unwrap();
    }
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );

    let view = selection.resolve_page(&dirs, &root);
    assert_eq!(view.page_state(), selection.page_state(&dirs, &root));
    assert_eq!(view.page_state(), EntrySelectionState::Mixed);
    for (index, dir) in dirs.iter().enumerate() {
        let expected = match index {
            10 | 200 => EntrySelectionState::Mixed,
            _ => EntrySelectionState::Unselected,
        };
        assert_eq!(view.entry_state(index), expected);
        assert_eq!(selection.entry_state(dir, &root), expected);
    }
}
