use super::{
    DescendantCounts, EntrySelectionState, MAX_SELECTION_RULE_OVERRIDES, SelectionState,
    SelectionSummary,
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
fn selection_state_uses_paths_for_pure_positive_selection_and_prunes_descendants() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let photos = dir_entry("dir-photos", "photos", "photos");
    let nested_ancestry = ["root", "dir-photos"];
    let photo = file_entry("file-a", "a.jpg", "photos/a.jpg");

    selection.toggle(&photo, &nested_ancestry);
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
    selection.toggle(&photos, &root);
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
    selection.toggle(&photos, &root);
    selection.toggle(&big_file, &photos_ancestry);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&big_file, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&photos, &root),
        EntrySelectionState::Mixed
    );

    selection.toggle(&raw_dir, &photos_ancestry);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&raw_dir, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(
        selection.entry_state(&keep_file, &raw_ancestry),
        EntrySelectionState::Unselected
    );

    selection.toggle(&keep_file, &raw_ancestry);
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
    selection.toggle(&big_file, &photos_ancestry);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().excluded, 1);

    selection.toggle(&photos, &root);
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
    selection.toggle(&photos, &root);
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

    selection.toggle(&photos, &root);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Selected
    );

    // Toggling page inside an already-selected folder excludes the page items.
    selection.toggle_page(&page, &photos_ancestry);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.page_state(&page, &photos_ancestry),
        EntrySelectionState::Unselected
    );
    assert_eq!(selection.summary().excluded, 2);

    // Toggling page again removes those exclusions and restores pure positive selection.
    selection.toggle_page(&page, &photos_ancestry);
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

    selection.select_page(&[f1.clone(), f2.clone()], &root);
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
    selection.select_page(&[f1, f2], &root);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().files, 2);

    // Adding a folder makes total size unknown until recursive discovery.
    selection.toggle(&dir, &root);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(selection.summary().selected_file_bytes, None);
}

#[test]
fn duplicate_and_self_ancestry_entries_do_not_corrupt_counters_or_mixed_state() {
    let mut selection = SelectionState::default();
    let folder = dir_entry("dir-a", "a", "a");
    let malformed = ["root", "root", "dir-a"];

    assert!(selection.set(&folder, &malformed, true));
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&folder, &["root"]),
        EntrySelectionState::Selected
    );

    assert!(selection.set(&folder, &malformed, false));
    assert_descendant_counts_match_oracle(&selection);
    assert!(selection.descendant_counts.is_empty());
}

#[test]
fn rule_limit_rejection_preserves_counters_and_parent_pruning_frees_slots() {
    let mut selection = SelectionState::default();
    let root = ["root"];
    let parent = dir_entry("dir-bulk", "bulk", "bulk");
    let bulk_ancestry = ["root", "dir-bulk"];

    for index in 0..MAX_SELECTION_RULE_OVERRIDES {
        let entry = file_entry(
            &format!("f-{index}"),
            &format!("{index}.bin"),
            &format!("bulk/{index}.bin"),
        );
        assert!(selection.set(&entry, &bulk_ancestry, true));
    }
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&parent, &root),
        EntrySelectionState::Mixed
    );

    let overflow = file_entry("f-overflow", "extra.bin", "other/extra.bin");
    assert!(!selection.set(&overflow, &["root", "dir-other"], true));
    assert_eq!(
        selection.explicit_rule_count(),
        MAX_SELECTION_RULE_OVERRIDES
    );
    assert_descendant_counts_match_oracle(&selection);

    // Promoting the parent folder prunes all 4,096 child overrides first, freeing space for itself.
    assert!(selection.toggle(&parent, &root));
    assert_eq!(selection.explicit_rule_count(), 1);
    assert_descendant_counts_match_oracle(&selection);
    assert_eq!(
        selection.entry_state(&parent, &root),
        EntrySelectionState::Selected
    );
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
        assert!(selection.set(&f_a, &nested_a, true));
        assert!(selection.set(&f_b, &nested_b, true));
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
