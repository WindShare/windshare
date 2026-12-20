use std::collections::HashMap;
use windshare_host::{ReceiveEntry, ReceiveEntryKind, ReceiveSelection, ReceiveTransferKind};

#[cfg(test)]
#[path = "selection_tests.rs"]
mod tests;

pub const MAX_SELECTION_RULE_OVERRIDES: usize = 4_096;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SelectionLimitExceeded {
    pub required_rules: usize,
    pub target_selected: bool,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum EntrySelectionState {
    #[default]
    Unselected,
    Mixed,
    Selected,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct SelectionSummary {
    pub folders: usize,
    pub files: usize,
    pub excluded: usize,
    /// Exact total size only when the selection consists purely of files with known sizes.
    pub selected_file_bytes: Option<u64>,
}

impl SelectionSummary {
    pub const fn is_empty(self) -> bool {
        self.folders == 0 && self.files == 0
    }
}

/// Precomputed page and per-row selection states for a single explorer render pass.
///
/// Computing both together avoids scanning the page twice (header + rows) and
/// avoids allocating a per-row vector when no selection rules are active.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PageSelectionView {
    page: EntrySelectionState,
    entries: Vec<EntrySelectionState>,
}

impl PageSelectionView {
    pub const fn unselected() -> Self {
        Self {
            page: EntrySelectionState::Unselected,
            entries: Vec::new(),
        }
    }

    pub const fn page_state(&self) -> EntrySelectionState {
        self.page
    }

    pub fn entry_state(&self, index: usize) -> EntrySelectionState {
        self.entries
            .get(index)
            .copied()
            .unwrap_or(EntrySelectionState::Unselected)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct BuiltSelection {
    pub selection: ReceiveSelection,
    pub display_name: Option<String>,
    pub display_kind: Option<ReceiveTransferKind>,
}

impl BuiltSelection {
    pub fn entry(path: String, name: String, kind: ReceiveTransferKind) -> Self {
        Self {
            selection: ReceiveSelection::Paths(vec![path]),
            display_name: Some(name),
            display_kind: Some(kind),
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct DescendantCounts {
    selected: usize,
    unselected: usize,
}

impl DescendantCounts {
    const fn has_opposite(self, parent_selected: bool) -> bool {
        if parent_selected {
            self.unselected > 0
        } else {
            self.selected > 0
        }
    }

    const fn is_empty(self) -> bool {
        self.selected == 0 && self.unselected == 0
    }
}

#[derive(Clone, Debug)]
struct SelectionOverride {
    kind: ReceiveEntryKind,
    node_id: String,
    canonical_path: String,
    name: String,
    size: Option<u64>,
    selected: bool,
    /// Deduplicated authenticated directory IDs from the share's top breadcrumb
    /// down to this entry's parent (never containing `node_id` itself).
    parent_ancestry: Vec<String>,
}

/// Hierarchical 3-state selection model mirroring `core/transfer.SelectionRules`.
///
/// Every stored override strictly flips the value inherited from its nearest
/// ancestor directory override (defaulting to unselected). Pure positive
/// selections emit `ReceiveSelection::Paths` to avoid opaque full-tree probes;
/// selections with exclusions emit `ReceiveSelection::Nodes`.
#[derive(Default)]
pub struct SelectionState {
    revision: u64,
    directories: HashMap<String, SelectionOverride>,
    files: HashMap<String, SelectionOverride>,
    /// Derived per-ancestor counts of active descendant overrides so directory
    /// `Mixed` checks and empty-subtree pruning stay O(1) during explorer renders.
    descendant_counts: HashMap<String, DescendantCounts>,
}

impl SelectionState {
    pub fn is_empty(&self) -> bool {
        self.directories.is_empty() && self.files.is_empty()
    }

    pub const fn revision(&self) -> u64 {
        self.revision
    }

    pub fn clear(&mut self) {
        if self.is_empty() {
            return;
        }
        self.revision += 1;
        self.directories.clear();
        self.files.clear();
        self.descendant_counts.clear();
    }

    pub fn explicit_rule_count(&self) -> usize {
        self.directories.len() + self.files.len()
    }

    fn subtree_rule_count(&self, entry: &ReceiveEntry) -> usize {
        let id = &entry.node_id;
        match entry.kind {
            ReceiveEntryKind::File => usize::from(self.files.contains_key(id)),
            ReceiveEntryKind::Directory => {
                let descendants = self.descendant_counts.get(id).copied().unwrap_or_default();
                usize::from(self.directories.contains_key(id))
                    + descendants.selected
                    + descendants.unselected
            }
        }
    }

    fn inherited_selected<S: AsRef<str>>(
        &self,
        parent_ancestry: &[S],
        exclude_node_id: Option<&str>,
    ) -> bool {
        if self.directories.is_empty() {
            return false;
        }
        for ancestor_id in parent_ancestry.iter().rev() {
            let id = ancestor_id.as_ref();
            if exclude_node_id == Some(id) {
                continue;
            }
            if let Some(rule) = self.directories.get(id) {
                return rule.selected;
            }
        }
        false
    }

    fn entry_state_with_inherited(
        &self,
        entry: &ReceiveEntry,
        inherited: bool,
    ) -> EntrySelectionState {
        let map = match entry.kind {
            ReceiveEntryKind::Directory => &self.directories,
            ReceiveEntryKind::File => &self.files,
        };
        let selected = map
            .get(&entry.node_id)
            .map_or(inherited, |rule| rule.selected);
        if entry.kind == ReceiveEntryKind::File {
            return if selected {
                EntrySelectionState::Selected
            } else {
                EntrySelectionState::Unselected
            };
        }
        let has_opposite_descendant = self
            .descendant_counts
            .get(&entry.node_id)
            .is_some_and(|counts| counts.has_opposite(selected));
        if has_opposite_descendant {
            EntrySelectionState::Mixed
        } else if selected {
            EntrySelectionState::Selected
        } else {
            EntrySelectionState::Unselected
        }
    }

    pub fn entry_state<S: AsRef<str>>(
        &self,
        entry: &ReceiveEntry,
        parent_ancestry: &[S],
    ) -> EntrySelectionState {
        let inherited = self.inherited_selected(parent_ancestry, Some(entry.node_id.as_str()));
        self.entry_state_with_inherited(entry, inherited)
    }

    pub fn resolve_page<S: AsRef<str>>(
        &self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[S],
    ) -> PageSelectionView {
        if entries.is_empty() || self.is_empty() {
            return PageSelectionView::unselected();
        }
        let inherited = self.inherited_selected(parent_ancestry, None);
        let mut resolved = Vec::with_capacity(entries.len());
        let mut selected_count = 0usize;
        let mut has_any = false;
        for entry in entries {
            let state = self.entry_state_with_inherited(entry, inherited);
            match state {
                EntrySelectionState::Selected => {
                    selected_count += 1;
                    has_any = true;
                }
                EntrySelectionState::Mixed => has_any = true,
                EntrySelectionState::Unselected => {}
            }
            resolved.push(state);
        }
        let page = if selected_count == entries.len() {
            EntrySelectionState::Selected
        } else if has_any {
            EntrySelectionState::Mixed
        } else {
            EntrySelectionState::Unselected
        };
        PageSelectionView {
            page,
            entries: resolved,
        }
    }

    fn set_siblings<S: AsRef<str>>(
        &mut self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[S],
        selected: bool,
    ) -> Result<(), SelectionLimitExceeded> {
        if entries.is_empty() {
            return Ok(());
        }
        let inherited = match entries {
            [entry] => self.inherited_selected(parent_ancestry, Some(&entry.node_id)),
            _ => self.inherited_selected(parent_ancestry, None),
        };
        let needs_override = selected != inherited;
        let upper_bound = self.explicit_rule_count() + entries.len();
        if needs_override && upper_bound > MAX_SELECTION_RULE_OVERRIDES {
            // A catalog page contains distinct siblings. Each replaces its entire, disjoint
            // subtree with one rule, even when the folder freeing space sorts last.
            let replaced: usize = entries
                .iter()
                .map(|entry| self.subtree_rule_count(entry))
                .sum();
            let required_rules = upper_bound - replaced;
            if required_rules > MAX_SELECTION_RULE_OVERRIDES {
                return Err(SelectionLimitExceeded {
                    required_rules,
                    target_selected: selected,
                });
            }
        }

        // A rejected edit leaves the previous selection and its validation feedback intact.
        self.revision += 1;
        // Reclaim slots before inserting any siblings so even the intermediate set stays bounded.
        for entry in entries {
            if entry.kind == ReceiveEntryKind::Directory {
                self.clear_descendant_overrides(&entry.node_id);
            }
        }
        for entry in entries {
            if !needs_override {
                self.remove_override(entry.kind, &entry.node_id);
                continue;
            }
            self.insert_override(SelectionOverride {
                kind: entry.kind,
                node_id: entry.node_id.clone(),
                canonical_path: entry.canonical_path.clone(),
                name: entry.name.clone(),
                size: entry.size,
                selected,
                parent_ancestry: normalize_parent_ancestry(&entry.node_id, parent_ancestry),
            });
        }
        Ok(())
    }

    pub fn toggle<S: AsRef<str>>(
        &mut self,
        entry: &ReceiveEntry,
        parent_ancestry: &[S],
    ) -> Result<(), SelectionLimitExceeded> {
        let target = self.entry_state(entry, parent_ancestry) != EntrySelectionState::Selected;
        self.set_siblings(std::slice::from_ref(entry), parent_ancestry, target)
    }

    pub fn page_state<S: AsRef<str>>(
        &self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[S],
    ) -> EntrySelectionState {
        if entries.is_empty() || self.is_empty() {
            return EntrySelectionState::Unselected;
        }
        let inherited = self.inherited_selected(parent_ancestry, None);
        let mut selected_count = 0usize;
        let mut has_any = false;
        for entry in entries {
            match self.entry_state_with_inherited(entry, inherited) {
                EntrySelectionState::Selected => {
                    selected_count += 1;
                    has_any = true;
                }
                EntrySelectionState::Mixed => has_any = true,
                EntrySelectionState::Unselected => {}
            }
        }
        if selected_count == entries.len() {
            EntrySelectionState::Selected
        } else if has_any {
            EntrySelectionState::Mixed
        } else {
            EntrySelectionState::Unselected
        }
    }

    pub fn toggle_page<S: AsRef<str>>(
        &mut self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[S],
    ) -> Result<(), SelectionLimitExceeded> {
        let target = self.page_state(entries, parent_ancestry) != EntrySelectionState::Selected;
        self.set_siblings(entries, parent_ancestry, target)
    }

    pub fn select_page<S: AsRef<str>>(
        &mut self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[S],
    ) -> Result<(), SelectionLimitExceeded> {
        if self.page_state(entries, parent_ancestry) == EntrySelectionState::Selected {
            return Ok(());
        }
        self.set_siblings(entries, parent_ancestry, true)
    }

    pub fn summary(&self) -> SelectionSummary {
        let mut summary = SelectionSummary::default();
        for rule in self.directories.values() {
            if rule.selected {
                summary.folders += 1;
            } else {
                summary.excluded += 1;
            }
        }
        let mut file_bytes = 0_u64;
        let mut all_file_sizes_known = true;
        for rule in self.files.values() {
            if rule.selected {
                summary.files += 1;
                if let Some(size) = rule.size {
                    file_bytes = file_bytes.saturating_add(size);
                } else {
                    all_file_sizes_known = false;
                }
            } else {
                summary.excluded += 1;
            }
        }
        if summary.folders == 0
            && summary.excluded == 0
            && summary.files > 0
            && all_file_sizes_known
        {
            summary.selected_file_bytes = Some(file_bytes);
        }
        summary
    }

    pub fn build_selection(&self) -> Option<BuiltSelection> {
        let summary = self.summary();
        if summary.is_empty() {
            return None;
        }
        let mut included: Vec<&SelectionOverride> = self
            .directories
            .values()
            .chain(self.files.values())
            .filter(|rule| rule.selected)
            .collect();
        included.sort_by(|left, right| left.canonical_path.cmp(&right.canonical_path));

        let (display_name, display_kind) = if included.len() == 1 {
            let only = included[0];
            let kind = match only.kind {
                ReceiveEntryKind::File => ReceiveTransferKind::File,
                ReceiveEntryKind::Directory => ReceiveTransferKind::Directory,
            };
            (Some(only.name.clone()), Some(kind))
        } else {
            let label = format!("{} (+{})", included[0].name, included.len() - 1);
            (Some(label), Some(ReceiveTransferKind::Selection))
        };

        if summary.excluded == 0 {
            let paths: Vec<String> = included
                .iter()
                .map(|rule| rule.canonical_path.clone())
                .collect();
            return Some(BuiltSelection {
                selection: ReceiveSelection::Paths(paths),
                display_name,
                display_kind,
            });
        }

        let mut include_directory_ids = Vec::new();
        let mut exclude_directory_ids = Vec::new();
        for rule in self.directories.values() {
            if rule.selected {
                include_directory_ids.push(rule.node_id.clone());
            } else {
                exclude_directory_ids.push(rule.node_id.clone());
            }
        }
        let mut include_file_ids = Vec::new();
        let mut exclude_file_ids = Vec::new();
        for rule in self.files.values() {
            if rule.selected {
                include_file_ids.push(rule.node_id.clone());
            } else {
                exclude_file_ids.push(rule.node_id.clone());
            }
        }
        include_directory_ids.sort();
        include_file_ids.sort();
        exclude_directory_ids.sort();
        exclude_file_ids.sort();

        Some(BuiltSelection {
            selection: ReceiveSelection::Nodes {
                default_selected: false,
                include_directory_ids,
                include_file_ids,
                exclude_directory_ids,
                exclude_file_ids,
            },
            display_name,
            display_kind,
        })
    }

    fn insert_override(&mut self, rule: SelectionOverride) {
        self.increment_ancestor_counts(&rule.parent_ancestry, rule.selected);
        let map = match rule.kind {
            ReceiveEntryKind::Directory => &mut self.directories,
            ReceiveEntryKind::File => &mut self.files,
        };
        if let Some(previous) = map.insert(rule.node_id.clone(), rule) {
            self.decrement_ancestor_counts(&previous.parent_ancestry, previous.selected);
        }
    }

    fn remove_override(&mut self, kind: ReceiveEntryKind, node_id: &str) {
        let map = match kind {
            ReceiveEntryKind::Directory => &mut self.directories,
            ReceiveEntryKind::File => &mut self.files,
        };
        if let Some(previous) = map.remove(node_id) {
            self.decrement_ancestor_counts(&previous.parent_ancestry, previous.selected);
        }
    }

    fn clear_descendant_overrides(&mut self, directory_id: &str) {
        if !self.descendant_counts.contains_key(directory_id) {
            return;
        }
        let mut removed = Vec::new();
        self.directories.retain(|_, rule| {
            let keep = !rule.parent_ancestry.iter().any(|id| id == directory_id);
            if !keep {
                removed.push((rule.selected, std::mem::take(&mut rule.parent_ancestry)));
            }
            keep
        });
        self.files.retain(|_, rule| {
            let keep = !rule.parent_ancestry.iter().any(|id| id == directory_id);
            if !keep {
                removed.push((rule.selected, std::mem::take(&mut rule.parent_ancestry)));
            }
            keep
        });
        for (selected, ancestors) in removed {
            self.decrement_ancestor_counts(&ancestors, selected);
        }
    }

    fn increment_ancestor_counts(&mut self, parent_ancestry: &[String], selected: bool) {
        for ancestor_id in parent_ancestry {
            let counts = self
                .descendant_counts
                .entry(ancestor_id.clone())
                .or_default();
            if selected {
                counts.selected += 1;
            } else {
                counts.unselected += 1;
            }
        }
    }

    fn decrement_ancestor_counts(&mut self, parent_ancestry: &[String], selected: bool) {
        for ancestor_id in parent_ancestry {
            if let Some(counts) = self.descendant_counts.get_mut(ancestor_id) {
                if selected {
                    debug_assert!(
                        counts.selected > 0,
                        "selection descendant counter underflow"
                    );
                    counts.selected = counts.selected.saturating_sub(1);
                } else {
                    debug_assert!(
                        counts.unselected > 0,
                        "selection descendant counter underflow"
                    );
                    counts.unselected = counts.unselected.saturating_sub(1);
                }
                if counts.is_empty() {
                    self.descendant_counts.remove(ancestor_id);
                }
            }
        }
    }
}

fn normalize_parent_ancestry<S: AsRef<str>>(node_id: &str, parent_ancestry: &[S]) -> Vec<String> {
    let mut normalized = Vec::with_capacity(parent_ancestry.len());
    for ancestor_id in parent_ancestry {
        let id = ancestor_id.as_ref();
        if id != node_id && !normalized.iter().any(|existing| existing == id) {
            normalized.push(id.to_owned());
        }
    }
    normalized
}
