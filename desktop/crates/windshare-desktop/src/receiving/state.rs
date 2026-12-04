use crate::localization::{Language, Text};
use gpui::{AppContext, Context, Entity};
use std::{
    collections::{BTreeMap, HashMap},
    path::Path,
};
use windshare_host::{ReceiveContentPath, ReceiveEntry, ReceiveEntryKind, ReceiveTransferKind};
use windshare_ui::{Icon, Input, Tone};

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;

#[derive(Default)]
pub struct SelectionState {
    items: BTreeMap<String, ReceiveEntryKind>,
}

impl SelectionState {
    pub fn clear(&mut self) {
        self.items.clear();
    }

    pub fn is_covered_by_ancestor(&self, canonical_path: &str) -> bool {
        let mut remainder = canonical_path;
        while let Some((parent, _)) = remainder.rsplit_once('/') {
            if self.items.get(parent) == Some(&ReceiveEntryKind::Directory) {
                return true;
            }
            remainder = parent;
        }
        false
    }

    pub fn is_selected(&self, canonical_path: &str) -> bool {
        self.items.contains_key(canonical_path) || self.is_covered_by_ancestor(canonical_path)
    }

    pub fn toggle(&mut self, canonical_path: &str, kind: ReceiveEntryKind) {
        if self.is_covered_by_ancestor(canonical_path) {
            return;
        }
        if self.items.remove(canonical_path).is_some() {
            return;
        }
        if kind == ReceiveEntryKind::Directory {
            let prefix = format!("{canonical_path}/");
            self.items.retain(|path, _| !path.starts_with(&prefix));
        }
        self.items.insert(canonical_path.to_owned(), kind);
    }

    pub fn toggle_page(&mut self, entries: &[ReceiveEntry]) {
        let selectable: Vec<&ReceiveEntry> = entries
            .iter()
            .filter(|entry| !self.is_covered_by_ancestor(&entry.canonical_path))
            .collect();
        if selectable.is_empty() {
            return;
        }
        let all_checked = selectable
            .iter()
            .all(|entry| self.items.contains_key(&entry.canonical_path));
        if all_checked {
            for entry in selectable {
                self.items.remove(&entry.canonical_path);
            }
            return;
        }
        for entry in selectable {
            if entry.kind == ReceiveEntryKind::Directory {
                let prefix = format!("{}/", entry.canonical_path);
                self.items.retain(|path, _| !path.starts_with(&prefix));
            }
            self.items.insert(entry.canonical_path.clone(), entry.kind);
        }
    }

    pub fn all_page_selected(&self, entries: &[ReceiveEntry]) -> bool {
        !entries.is_empty()
            && entries
                .iter()
                .all(|entry| self.is_selected(&entry.canonical_path))
    }

    pub fn len(&self) -> usize {
        self.items.len()
    }

    pub fn paths(&self) -> Vec<String> {
        self.items.keys().cloned().collect()
    }

    pub fn transfer_kind(&self) -> Option<ReceiveTransferKind> {
        match self.items.len() {
            0 => None,
            1 => self.items.values().next().map(|kind| match kind {
                ReceiveEntryKind::File => ReceiveTransferKind::File,
                ReceiveEntryKind::Directory => ReceiveTransferKind::Directory,
            }),
            _ => Some(ReceiveTransferKind::Selection),
        }
    }
}

pub struct ReceiveUiState {
    pub key_input: Entity<Input>,
    session_id: String,
    selection: SelectionState,
    entry_transfers: HashMap<String, String>,
    pub inline_transfer_op: Option<String>,
}

impl ReceiveUiState {
    pub fn new(locale: Language, cx: &mut Context<crate::desktop::Desktop>) -> Self {
        let key_input = cx.new(|cx| {
            Input::new(locale.text(Text::DecryptionKey), cx)
                .placeholder(locale.text(Text::DecryptionKeyPlaceholder))
                .accent(Tone::Lavender)
        });
        Self {
            key_input,
            session_id: String::new(),
            selection: SelectionState::default(),
            entry_transfers: HashMap::new(),
            inline_transfer_op: None,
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

    pub fn sync_session(&mut self, session_id: Option<&str>) {
        let next = session_id.unwrap_or_default();
        if self.session_id != next {
            self.session_id.clear();
            self.session_id.push_str(next);
            self.selection.clear();
            self.entry_transfers.clear();
            self.inline_transfer_op = None;
        }
    }

    pub fn clear_selection(&mut self) {
        self.selection.clear();
    }

    pub fn toggle_entry(&mut self, canonical_path: &str, kind: ReceiveEntryKind) {
        self.selection.toggle(canonical_path, kind);
    }

    pub fn toggle_page(&mut self, entries: &[ReceiveEntry]) {
        self.selection.toggle_page(entries);
    }

    pub fn all_page_selected(&self, entries: &[ReceiveEntry]) -> bool {
        self.selection.all_page_selected(entries)
    }

    pub fn is_covered_by_ancestor(&self, canonical_path: &str) -> bool {
        self.selection.is_covered_by_ancestor(canonical_path)
    }

    pub fn is_selected(&self, canonical_path: &str) -> bool {
        self.selection.is_selected(canonical_path)
    }

    pub fn selected_count(&self) -> usize {
        self.selection.len()
    }

    pub fn selected_paths(&self) -> Vec<String> {
        self.selection.paths()
    }

    pub fn selection_kind(&self) -> Option<ReceiveTransferKind> {
        self.selection.transfer_kind()
    }

    pub fn record_entry_transfer(&mut self, canonical_path: String, op_id: String) {
        self.entry_transfers.insert(canonical_path, op_id);
    }

    pub fn entry_transfer_op(&self, canonical_path: &str) -> Option<&str> {
        self.entry_transfers.get(canonical_path).map(String::as_str)
    }
}

pub fn file_icon_for_name(name: &str) -> (Icon, Tone) {
    let ext = Path::new(name)
        .extension()
        .and_then(|value| value.to_str())
        .map(str::to_ascii_lowercase);
    match ext.as_deref() {
        Some("png" | "jpg" | "jpeg" | "webp" | "gif" | "svg" | "bmp" | "heic" | "avif") => {
            (Icon::Image, Tone::Peach)
        }
        Some("mp3" | "flac" | "wav" | "ogg" | "m4a" | "aac" | "opus") => {
            (Icon::Music, Tone::Lavender)
        }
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
