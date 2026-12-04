use crate::localization::{Language, Text};
use gpui::{AppContext, Context, Entity};
use std::{collections::BTreeSet, path::Path};
use windshare_host::ReceiveContentPath;
use windshare_ui::{Icon, Input, Tone};

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;

pub struct ReceiveUiState {
    pub key_input: Entity<Input>,
    session_id: String,
    selected_paths: BTreeSet<String>,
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
            selected_paths: BTreeSet::new(),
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
            self.selected_paths.clear();
            self.inline_transfer_op = None;
        }
    }

    pub fn clear_selection(&mut self) {
        self.selected_paths.clear();
    }

    pub fn toggle_path(&mut self, canonical_path: &str) {
        if !self.selected_paths.remove(canonical_path) {
            self.selected_paths.insert(canonical_path.to_owned());
        }
    }

    pub fn is_selected(&self, canonical_path: &str) -> bool {
        self.selected_paths.contains(canonical_path)
    }

    pub fn selected_count(&self) -> usize {
        self.selected_paths.len()
    }

    pub fn selected_paths(&self) -> Vec<String> {
        self.selected_paths.iter().cloned().collect()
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
