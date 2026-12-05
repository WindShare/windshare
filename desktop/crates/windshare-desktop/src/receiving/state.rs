pub use super::transfer_binding::{
    EntryTransferBadge, find_inline_single_file_transfer, host_entry_transfer_badge,
    host_entry_transfer_badges, reconcile_inline_single_file_op, transfer_to_entry_badge,
};
use super::{
    preview_controller::{ActiveReceivePreview, drop_preview_image},
    progress_motion::TransferPresentationState,
};
use crate::localization::{Language, Text};
use gpui::{App, AppContext, Context, Entity, FocusHandle, Task, Window};
use std::{
    collections::{HashMap, HashSet},
    path::Path,
    time::Duration,
};
use windshare_host::{
    Model, ReceiveContentPath, ReceiveEntry, ReceiveEntryKind, ReceiveSelection, ReceiveSession,
    ReceiveTransfer, ReceiveTransferKind,
};
use windshare_ui::{Icon, Input, Tone};

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;

pub const MAX_SELECTION_RULE_OVERRIDES: usize = 4_096;
/// Latin-column display width threshold above which truncated item names show a full-name tooltip.
pub const LONG_NAME_TOOLTIP_COLUMNS: usize = 20;
/// Latin-column display width threshold above which truncated headings/dialog titles show a tooltip.
pub const LONG_TITLE_TOOLTIP_COLUMNS: usize = 24;
/// Grace delay before revealing in-place browse loading chrome so fast LAN transitions never flash.
pub const BROWSE_LOADING_REVEAL_DELAY: Duration = Duration::from_millis(220);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EntrySelectionState {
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

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct BuiltSelection {
    pub selection: ReceiveSelection,
    pub display_name: Option<String>,
    pub display_kind: Option<ReceiveTransferKind>,
    pub single_canonical_path: Option<String>,
}

#[derive(Clone, Debug)]
struct SelectionOverride {
    kind: ReceiveEntryKind,
    node_id: String,
    canonical_path: String,
    name: String,
    size: Option<u64>,
    selected: bool,
    /// Authenticated directory IDs from the share's top breadcrumb down to
    /// this entry's parent (excluding this entry's own node ID).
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
    directories: HashMap<String, SelectionOverride>,
    files: HashMap<String, SelectionOverride>,
}

impl SelectionState {
    pub fn clear(&mut self) {
        self.directories.clear();
        self.files.clear();
    }

    pub fn explicit_rule_count(&self) -> usize {
        self.directories.len() + self.files.len()
    }

    fn inherited_selected(&self, parent_ancestry: &[String]) -> bool {
        for ancestor_id in parent_ancestry.iter().rev() {
            if let Some(rule) = self.directories.get(ancestor_id) {
                return rule.selected;
            }
        }
        false
    }

    fn effective_selected(&self, entry: &ReceiveEntry, parent_ancestry: &[String]) -> bool {
        let map = match entry.kind {
            ReceiveEntryKind::Directory => &self.directories,
            ReceiveEntryKind::File => &self.files,
        };
        if let Some(rule) = map.get(&entry.node_id) {
            return rule.selected;
        }
        self.inherited_selected(parent_ancestry)
    }

    pub fn entry_state(
        &self,
        entry: &ReceiveEntry,
        parent_ancestry: &[String],
    ) -> EntrySelectionState {
        let selected = self.effective_selected(entry, parent_ancestry);
        if entry.kind == ReceiveEntryKind::File {
            return if selected {
                EntrySelectionState::Selected
            } else {
                EntrySelectionState::Unselected
            };
        }
        let has_opposite_descendant =
            self.directories
                .values()
                .chain(self.files.values())
                .any(|rule| {
                    rule.node_id != entry.node_id
                        && rule.selected != selected
                        && rule.parent_ancestry.iter().any(|id| id == &entry.node_id)
                });
        if has_opposite_descendant {
            EntrySelectionState::Mixed
        } else if selected {
            EntrySelectionState::Selected
        } else {
            EntrySelectionState::Unselected
        }
    }

    pub fn set(
        &mut self,
        entry: &ReceiveEntry,
        parent_ancestry: &[String],
        selected: bool,
    ) -> bool {
        if entry.kind == ReceiveEntryKind::Directory {
            self.clear_descendant_overrides(&entry.node_id);
        }
        let inherited = self.inherited_selected(parent_ancestry);
        let at_limit = self.explicit_rule_count() >= MAX_SELECTION_RULE_OVERRIDES;
        let map = match entry.kind {
            ReceiveEntryKind::Directory => &mut self.directories,
            ReceiveEntryKind::File => &mut self.files,
        };
        if selected == inherited {
            map.remove(&entry.node_id);
            return true;
        }
        if !map.contains_key(&entry.node_id) && at_limit {
            return false;
        }
        map.insert(
            entry.node_id.clone(),
            SelectionOverride {
                kind: entry.kind,
                node_id: entry.node_id.clone(),
                canonical_path: entry.canonical_path.clone(),
                name: entry.name.clone(),
                size: entry.size,
                selected,
                parent_ancestry: parent_ancestry.to_vec(),
            },
        );
        true
    }

    pub fn toggle(&mut self, entry: &ReceiveEntry, parent_ancestry: &[String]) -> bool {
        let target = self.entry_state(entry, parent_ancestry) != EntrySelectionState::Selected;
        self.set(entry, parent_ancestry, target)
    }

    pub fn page_state(
        &self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[String],
    ) -> EntrySelectionState {
        if entries.is_empty() {
            return EntrySelectionState::Unselected;
        }
        let mut selected_count = 0usize;
        let mut has_any = false;
        for entry in entries {
            match self.entry_state(entry, parent_ancestry) {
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

    pub fn toggle_page(&mut self, entries: &[ReceiveEntry], parent_ancestry: &[String]) {
        if entries.is_empty() {
            return;
        }
        let target = self.page_state(entries, parent_ancestry) != EntrySelectionState::Selected;
        for entry in entries {
            let _ = self.set(entry, parent_ancestry, target);
        }
    }

    pub fn select_page(&mut self, entries: &[ReceiveEntry], parent_ancestry: &[String]) {
        for entry in entries {
            let _ = self.set(entry, parent_ancestry, true);
        }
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
            let single_canonical_path = (paths.len() == 1).then(|| paths[0].clone());
            return Some(BuiltSelection {
                selection: ReceiveSelection::Paths(paths),
                display_name,
                display_kind,
                single_canonical_path,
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
            single_canonical_path: None,
        })
    }

    fn clear_descendant_overrides(&mut self, directory_id: &str) {
        self.directories.retain(|_, rule| {
            rule.node_id == directory_id
                || !rule.parent_ancestry.iter().any(|id| id == directory_id)
        });
        self.files
            .retain(|_, rule| !rule.parent_ancestry.iter().any(|id| id == directory_id));
    }
}

/// Pure in-memory context when the user clicks "Open link" from a cross-restart
/// unfinished transfer. Never persisted and never stores links or read keys.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PendingResumeTarget {
    pub operation_id: String,
    pub name: String,
    pub saved_bytes: u64,
    pub share_instance: String,
}

impl PendingResumeTarget {
    pub fn from_transfer(transfer: &ReceiveTransfer, locale: Language) -> Self {
        let name = if transfer.name.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            transfer.name.clone()
        };
        Self {
            operation_id: transfer.operation_id.clone(),
            name,
            saved_bytes: transfer.completed_bytes,
            share_instance: transfer.share_instance.clone(),
        }
    }
}

pub struct ReceiveUiState {
    pub key_input: Entity<Input>,
    pub resume_focus: FocusHandle,
    session_id: String,
    selection: SelectionState,
    /// Single-revision optimistic guard preventing duplicate clicks before the host
    /// emits the snapshot confirming the queued download or resume.
    pending_entry_downloads: HashMap<String, u64>,
    dismissed_dock_ops: HashSet<String>,
    pub pending_resume: Option<PendingResumeTarget>,
    pending_resume_focused_session: Option<String>,
    pub inline_transfer_op: Option<String>,
    pub active_preview: Option<ActiveReceivePreview>,
    preview_generation: u64,
    auto_preview_attempted: Option<(String, String)>,
    browse_loading_visible: bool,
    browse_loading_timer: Option<Task<()>>,
    pub transfer_motion: TransferPresentationState,
    statusbar_receive_visible: bool,
    statusbar_receive_timer: Option<Task<()>>,
}

impl ReceiveUiState {
    pub fn new(locale: Language, cx: &mut Context<crate::desktop::Desktop>) -> Self {
        let key_input = cx.new(|cx| {
            Input::new(locale.text(Text::DecryptionKey), cx)
                .placeholder(locale.text(Text::DecryptionKeyPlaceholder))
                .accent(Tone::Lavender)
                .password()
        });
        Self {
            key_input,
            resume_focus: cx.focus_handle(),
            session_id: String::new(),
            selection: SelectionState::default(),
            pending_entry_downloads: HashMap::new(),
            dismissed_dock_ops: HashSet::new(),
            pending_resume: None,
            pending_resume_focused_session: None,
            inline_transfer_op: None,
            active_preview: None,
            preview_generation: 0,
            auto_preview_attempted: None,
            browse_loading_visible: false,
            browse_loading_timer: None,
            transfer_motion: TransferPresentationState::default(),
            statusbar_receive_visible: false,
            statusbar_receive_timer: None,
        }
    }

    pub const fn statusbar_receive_visible(&self) -> bool {
        self.statusbar_receive_visible
    }

    pub fn set_statusbar_receive_visible(&mut self, visible: bool) {
        self.statusbar_receive_visible = visible;
        self.statusbar_receive_timer = None;
    }

    pub const fn has_statusbar_receive_timer(&self) -> bool {
        self.statusbar_receive_timer.is_some()
    }

    pub fn set_statusbar_receive_timer(&mut self, timer: Task<()>) {
        self.statusbar_receive_timer = Some(timer);
    }

    pub const fn browse_loading_visible(&self) -> bool {
        self.browse_loading_visible
    }

    pub fn set_browse_loading_visible(&mut self, visible: bool) {
        self.browse_loading_visible = visible;
        self.browse_loading_timer = None;
    }

    pub const fn has_browse_loading_timer(&self) -> bool {
        self.browse_loading_timer.is_some()
    }

    pub fn set_browse_loading_timer(&mut self, timer: Task<()>) {
        self.browse_loading_timer = Some(timer);
    }

    pub fn set_pending_resume(&mut self, target: PendingResumeTarget) {
        self.pending_resume = Some(target);
        self.pending_resume_focused_session = None;
    }

    pub fn clear_pending_resume(&mut self) {
        self.pending_resume = None;
        self.pending_resume_focused_session = None;
    }

    pub fn clear_pending_resume_for(&mut self, operation_id: &str) {
        if self
            .pending_resume
            .as_ref()
            .is_some_and(|target| target.operation_id == operation_id)
        {
            self.clear_pending_resume();
        }
    }

    pub fn mark_pending_resume_focused(&mut self, session_id: &str) -> bool {
        if self.pending_resume_focused_session.as_deref() == Some(session_id) {
            return false;
        }
        self.pending_resume_focused_session = Some(session_id.to_owned());
        true
    }

    pub const fn next_preview_generation(&mut self) -> u64 {
        self.preview_generation += 1;
        self.preview_generation
    }

    pub fn mark_auto_preview_attempted(&mut self, session_id: &str, file_id: &str) -> bool {
        if self
            .auto_preview_attempted
            .as_ref()
            .is_some_and(|(sid, fid)| sid == session_id && fid == file_id)
        {
            return false;
        }
        self.auto_preview_attempted = Some((session_id.to_owned(), file_id.to_owned()));
        true
    }

    pub fn clear_preview(&mut self, window: Option<&mut Window>, cx: &mut App) {
        if let Some(previous) = self.active_preview.take() {
            drop_preview_image(&previous, window, cx);
        }
    }

    pub fn cancel_loading_preview(&mut self, window: Option<&mut Window>, cx: &mut App) {
        if self
            .active_preview
            .as_ref()
            .is_some_and(ActiveReceivePreview::is_loading)
        {
            self.clear_preview(window, cx);
        }
    }

    pub fn update_labels(&self, locale: Language, cx: &mut gpui::App) {
        self.key_input.update(cx, |input, cx| {
            input.set_labels(
                locale.text(Text::DecryptionKey),
                locale.text(Text::DecryptionKeyPlaceholder),
                cx,
            );
        });
    }

    pub fn reconcile_inline_transfer_op(&mut self, previous: &Model, current: &Model) {
        self.inline_transfer_op =
            reconcile_inline_single_file_op(self.inline_transfer_op.as_deref(), previous, current);
    }

    pub fn sync_session(&mut self, session_id: Option<&str>) -> bool {
        let next = session_id.unwrap_or_default();
        if self.session_id != next {
            self.session_id.clear();
            self.session_id.push_str(next);
            self.selection.clear();
            self.pending_entry_downloads.clear();
            self.dismissed_dock_ops.clear();
            self.inline_transfer_op = None;
            self.auto_preview_attempted = None;
            self.browse_loading_visible = false;
            self.browse_loading_timer = None;
            return true;
        }
        false
    }

    pub fn dismiss_dock_transfer(&mut self, operation_id: &str) {
        self.dismissed_dock_ops.insert(operation_id.to_owned());
    }

    pub fn undismiss_dock_transfer(&mut self, operation_id: &str) {
        self.dismissed_dock_ops.remove(operation_id);
    }

    pub fn undismiss_active_dock_transfers(&mut self, model: &Model) {
        if self.dismissed_dock_ops.is_empty() {
            return;
        }
        self.dismissed_dock_ops.retain(|op_id| {
            !model
                .receives
                .iter()
                .any(|transfer| transfer.operation_id == *op_id && transfer.is_active())
        });
    }

    pub fn is_dock_transfer_dismissed(&self, operation_id: &str) -> bool {
        self.dismissed_dock_ops.contains(operation_id)
    }

    pub fn clear_selection(&mut self) {
        self.selection.clear();
    }

    pub fn toggle_entry(&mut self, entry: &ReceiveEntry, parent_ancestry: &[String]) {
        let _ = self.selection.toggle(entry, parent_ancestry);
    }

    pub fn toggle_page(&mut self, entries: &[ReceiveEntry], parent_ancestry: &[String]) {
        self.selection.toggle_page(entries, parent_ancestry);
    }

    pub fn select_page(&mut self, entries: &[ReceiveEntry], parent_ancestry: &[String]) {
        self.selection.select_page(entries, parent_ancestry);
    }

    pub fn entry_selection_state(
        &self,
        entry: &ReceiveEntry,
        parent_ancestry: &[String],
    ) -> EntrySelectionState {
        self.selection.entry_state(entry, parent_ancestry)
    }

    pub fn page_selection_state(
        &self,
        entries: &[ReceiveEntry],
        parent_ancestry: &[String],
    ) -> EntrySelectionState {
        self.selection.page_state(entries, parent_ancestry)
    }

    pub fn selection_summary(&self) -> SelectionSummary {
        self.selection.summary()
    }

    pub fn build_selection(&self) -> Option<BuiltSelection> {
        self.selection.build_selection()
    }

    pub fn mark_entry_download_pending(&mut self, canonical_path: String, launched_revision: u64) {
        self.pending_entry_downloads
            .insert(canonical_path, launched_revision);
    }

    pub fn prune_pending_entry_downloads(&mut self, current_revision: u64) {
        self.pending_entry_downloads
            .retain(|_, launched_revision| *launched_revision == current_revision);
    }

    pub fn resolve_entry_transfer_badge<'a>(
        &self,
        model_revision: u64,
        host_badges: &'a HashMap<&'a str, EntryTransferBadge>,
        canonical_path: &str,
    ) -> Option<&'a EntryTransferBadge> {
        static DOWNLOADING: EntryTransferBadge = EntryTransferBadge::Downloading;
        if self
            .pending_entry_downloads
            .get(canonical_path)
            .is_some_and(|launched_revision| *launched_revision == model_revision)
        {
            return Some(&DOWNLOADING);
        }
        host_badges.get(canonical_path)
    }

    pub fn entry_transfer_badge(
        &self,
        model: &Model,
        session: &ReceiveSession,
        canonical_path: &str,
    ) -> Option<EntryTransferBadge> {
        if self
            .pending_entry_downloads
            .get(canonical_path)
            .is_some_and(|launched_revision| *launched_revision == model.revision)
        {
            return Some(EntryTransferBadge::Downloading);
        }
        host_entry_transfer_badge(model, session, canonical_path)
    }

    pub fn is_entry_downloading(
        &self,
        model: &Model,
        session: &ReceiveSession,
        canonical_path: &str,
    ) -> bool {
        matches!(
            self.entry_transfer_badge(model, session, canonical_path),
            Some(EntryTransferBadge::Downloading)
        )
    }
}

/// Estimates display width in Latin-column units (non-ASCII counts as 2) to decide
/// whether a truncated filename or folder heading benefits from a full-name tooltip.
pub fn display_width_columns(text: &str) -> usize {
    text.chars()
        .map(|ch| if ch.is_ascii() { 1 } else { 2 })
        .sum()
}

pub fn file_icon_for_name(name: &str) -> (Icon, Tone) {
    let ext = Path::new(name)
        .extension()
        .and_then(|value| value.to_str())
        .map(str::to_ascii_lowercase);
    match ext.as_deref() {
        Some(
            "png" | "jpg" | "jpeg" | "webp" | "gif" | "svg" | "bmp" | "heic" | "avif" | "ico"
            | "tif" | "tiff",
        ) => (Icon::Image, Tone::Peach),
        Some("mp4" | "mkv" | "mov" | "webm" | "avi" | "m4v" | "wmv" | "flv" | "mpg" | "mpeg") => {
            (Icon::Video, Tone::Rose)
        }
        Some("mp3" | "flac" | "wav" | "ogg" | "m4a" | "aac" | "opus" | "wma" | "aiff") => {
            (Icon::Music, Tone::Lavender)
        }
        Some(
            "zip" | "tar" | "gz" | "tgz" | "7z" | "rar" | "xz" | "zst" | "bz2" | "iso" | "dmg",
        ) => (Icon::Archive, Tone::Peach),
        Some(
            "pdf" | "md" | "txt" | "rtf" | "doc" | "docx" | "xls" | "xlsx" | "ppt" | "pptx" | "csv"
            | "json" | "yaml" | "yml" | "toml" | "xml" | "html" | "css" | "js" | "ts" | "tsx"
            | "jsx" | "rs" | "go" | "py" | "java" | "c" | "cpp" | "h" | "sh" | "ps1" | "sql"
            | "log",
        ) => (Icon::FileText, Tone::Mint),
        _ => (Icon::File, Tone::Blue),
    }
}

pub const fn content_path_text(path: ReceiveContentPath) -> (Text, Tone) {
    match path {
        ReceiveContentPath::Direct => (Text::RouteDirect, Tone::Mint),
        ReceiveContentPath::Relay => (Text::RouteRelay, Tone::Neutral),
        ReceiveContentPath::DirectAndRelay => (Text::RouteParallel, Tone::Lavender),
    }
}

pub fn short_folder_name(path: &str) -> String {
    let candidate = Path::new(path);
    candidate
        .file_name()
        .and_then(|name| name.to_str())
        .filter(|name| !name.is_empty())
        .map_or_else(
            || Language::safe_display_name(path),
            Language::safe_display_name,
        )
}
