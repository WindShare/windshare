use crate::localization::{Language, Text};
use gpui::SharedString;
use std::path::Path;
use windshare_host::{Failure, ReceiveEntry, ReceiveEntryKind};

#[cfg(test)]
#[path = "preview_model_tests.rs"]
mod tests;

pub const MAX_PREVIEW_STILL_IMAGE_BYTES: u64 = 64 * 1024 * 1024;
pub const MAX_PREVIEW_IMAGE_DIMENSION: u32 = 16_384;
pub const MAX_PREVIEW_IMAGE_DECODED_BYTES: u64 = 128 * 1024 * 1024;
pub const MAX_PREVIEW_GIF_BYTES: u64 = 16 * 1024 * 1024;
pub const AUTO_PREVIEW_PHOTO_BYTES: u64 = 4 * 1024 * 1024;
pub const AUTO_PREVIEW_TIMEOUT_MS: u64 = 5_000;
const MAX_RENDERED_TEXT_BYTES: usize = 256 * 1024;
const MAX_DISPLAY_LINE_CHARS: usize = 240;
const TAB_WIDTH: usize = 4;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewOrigin {
    /// Embedded on the single-file Receive card; may also be temporarily expanded
    /// into `Overlay::ReceivePreview` while ready and survives lightbox dismissal.
    InlineSingleFile,
    /// Owned exclusively by the Explorer `Overlay::ReceivePreview` lightbox;
    /// closing the overlay tears down the preview and clearing the preview closes it.
    ExplorerModal,
}

impl PreviewOrigin {
    pub const fn is_inline(self) -> bool {
        matches!(self, Self::InlineSingleFile)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewLoadState {
    Loading { automatic: bool },
    Ready,
    Failed { source_changed: bool },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DownloadPreviewAction {
    Keep,
    ClearAndCloseOverlay,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum OverlayDismissAction {
    KeepPreview,
    ClearPreview,
}

pub const fn download_preview_action(state: PreviewLoadState) -> DownloadPreviewAction {
    match state {
        // Yield in-flight preview reads so explicit downloads do not fetch the
        // same file twice over P2P/relay; decoded media and failure cards stay put.
        PreviewLoadState::Loading { .. } => DownloadPreviewAction::ClearAndCloseOverlay,
        PreviewLoadState::Ready | PreviewLoadState::Failed { .. } => DownloadPreviewAction::Keep,
    }
}

pub const fn preview_overlay_dismiss_action(origin: PreviewOrigin) -> OverlayDismissAction {
    match origin {
        PreviewOrigin::InlineSingleFile => OverlayDismissAction::KeepPreview,
        PreviewOrigin::ExplorerModal => OverlayDismissAction::ClearPreview,
    }
}

pub const fn can_expand_inline_preview(origin: PreviewOrigin, state: PreviewLoadState) -> bool {
    matches!(
        (origin, state),
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Ready)
    )
}

pub const fn should_clear_inline_preview_on_source_drift(
    origin: PreviewOrigin,
    state: PreviewLoadState,
    clear_loading: bool,
) -> bool {
    match (origin, state) {
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Loading { .. }) => clear_loading,
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Failed { source_changed }) => {
            !source_changed
        }
        _ => false,
    }
}

#[derive(Clone, Debug)]
pub enum PreviewFailureReason {
    Unsupported,
    TooLarge,
    RevisionChanged,
    Corrupt,
    SessionUnavailable,
    Host(Failure),
}

impl PreviewFailureReason {
    pub fn message(&self, locale: Language) -> String {
        match self {
            Self::Unsupported => locale.text(Text::PreviewUnsupportedError).to_owned(),
            Self::TooLarge => locale.text(Text::PreviewTooLargeError).to_owned(),
            Self::RevisionChanged => locale.text(Text::PreviewRevisionChangedError).to_owned(),
            Self::Corrupt => locale.text(Text::PreviewCorruptError).to_owned(),
            Self::SessionUnavailable => {
                locale.text(Text::PreviewSessionUnavailableError).to_owned()
            }
            // Prefer structured engine localization when present; fall back to a
            // localized preview message so raw transport/I/O errors never leak into UI.
            Self::Host(failure) => locale
                .engine_failure_message(failure)
                .unwrap_or_else(|| locale.text(Text::PreviewFailedError).to_owned()),
        }
    }

    pub const fn is_source_changed(&self) -> bool {
        matches!(self, Self::RevisionChanged)
    }

    /// Whether an inline preview error card should offer "Hide preview" to return
    /// to the single-file download stage.
    ///
    /// `RevisionChanged` proves the sole file on this link can no longer be read,
    /// so hiding the card must not resurrect doomed download or preview actions.
    pub const fn allows_inline_dismiss(&self) -> bool {
        !self.is_source_changed()
    }

    /// Whether an opportunistic `AutoPhoto` failure should clear silently instead
    /// of surfacing an error card.
    ///
    /// Format, decode, timeout, and transient errors stay silent so automatic preview
    /// never interrupts direct downloads; confirmed `RevisionChanged` surfaces because
    /// the link itself cannot deliver the file.
    pub const fn suppresses_auto_preview_error(&self) -> bool {
        !self.is_source_changed()
    }

    /// Whether downloading the original file on the current link remains viable.
    pub fn allows_original_download(&self) -> bool {
        !self.is_link_or_session_terminal()
    }

    /// Whether retrying preview on this same link can plausibly succeed.
    pub fn allows_retry(&self) -> bool {
        !self.is_link_or_session_terminal()
    }

    fn is_link_or_session_terminal(&self) -> bool {
        match self {
            Self::RevisionChanged | Self::SessionUnavailable => true,
            Self::Host(failure) => matches!(
                failure.engine_code.as_deref(),
                Some("share_stopped" | "relay_access_denied")
            ),
            Self::Unsupported | Self::TooLarge | Self::Corrupt => false,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewCapability {
    Image { auto_photo: bool },
    Text,
    Unsupported,
}

impl PreviewCapability {
    pub const fn is_supported(self) -> bool {
        !matches!(self, Self::Unsupported)
    }

    pub const fn allows_text(self) -> bool {
        matches!(self, Self::Text)
    }

    pub const fn is_auto_photo(self) -> bool {
        matches!(self, Self::Image { auto_photo: true })
    }
}

/// Classifies whether a catalog file can be previewed in-app based on its
/// filename and known size bounds. The Go host still validates magic bytes,
/// pixel dimensions, GIF frame budgets, and UTF-8 text strictly on read.
pub fn file_preview_capability(name: &str, expected_size: Option<u64>) -> PreviewCapability {
    let ext = Path::new(name)
        .extension()
        .and_then(|value| value.to_str())
        .map(str::to_ascii_lowercase);
    match ext.as_deref() {
        Some("png" | "jpg" | "jpeg" | "webp") => {
            if expected_size.is_some_and(|size| size == 0 || size > MAX_PREVIEW_STILL_IMAGE_BYTES) {
                return PreviewCapability::Unsupported;
            }
            let auto_photo =
                expected_size.is_some_and(|size| size > 0 && size <= AUTO_PREVIEW_PHOTO_BYTES);
            PreviewCapability::Image { auto_photo }
        }
        Some("gif") => {
            if expected_size.is_some_and(|size| size == 0 || size > MAX_PREVIEW_GIF_BYTES) {
                return PreviewCapability::Unsupported;
            }
            PreviewCapability::Image { auto_photo: false }
        }
        Some(ext) if is_previewable_text_extension(ext) => PreviewCapability::Text,
        _ if is_known_text_filename(name) => PreviewCapability::Text,
        _ => PreviewCapability::Unsupported,
    }
}

pub fn can_preview_entry(entry: &ReceiveEntry) -> bool {
    entry.kind == ReceiveEntryKind::File
        && file_preview_capability(&entry.name, entry.size).is_supported()
}

fn is_previewable_text_extension(ext: &str) -> bool {
    matches!(
        ext,
        "txt"
            | "md"
            | "markdown"
            | "log"
            | "json"
            | "jsonl"
            | "yaml"
            | "yml"
            | "toml"
            | "xml"
            | "csv"
            | "tsv"
            | "ini"
            | "cfg"
            | "conf"
            | "env"
            | "properties"
            | "rs"
            | "go"
            | "ts"
            | "tsx"
            | "js"
            | "jsx"
            | "mjs"
            | "cjs"
            | "py"
            | "rb"
            | "java"
            | "kt"
            | "swift"
            | "c"
            | "cc"
            | "cpp"
            | "cxx"
            | "h"
            | "hpp"
            | "cs"
            | "php"
            | "sh"
            | "bash"
            | "zsh"
            | "ps1"
            | "bat"
            | "cmd"
            | "sql"
            | "html"
            | "htm"
            | "css"
            | "scss"
            | "less"
            | "vue"
            | "svelte"
            | "graphql"
            | "proto"
            | "makefile"
            | "cmake"
            | "dockerfile"
            | "gitignore"
            | "gitattributes"
            | "editorconfig"
    )
}

fn is_known_text_filename(name: &str) -> bool {
    let base = Path::new(name)
        .file_name()
        .and_then(|value| value.to_str())
        .unwrap_or(name);
    matches!(
        base.to_ascii_lowercase().as_str(),
        "readme"
            | "license"
            | "licence"
            | "copying"
            | "changelog"
            | "makefile"
            | "dockerfile"
            | "justfile"
            | "procfile"
            | ".gitignore"
            | ".gitattributes"
            | ".editorconfig"
            | ".env"
    )
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TextPreviewExtent {
    Complete,
    DisplayTruncated,
    SourceTruncated,
}

pub struct PreparedPreviewText {
    pub display: SharedString,
    pub clipboard: String,
    pub extent: TextPreviewExtent,
}

pub fn prepare_preview_text(raw: &str, source_truncated: bool) -> PreparedPreviewText {
    let mut clipboard = normalize_preview_text(raw);
    let (display, displayed_end) = render_preview_text(&clipboard, MAX_RENDERED_TEXT_BYTES);
    // A prefix cannot offer full-text copy. For complete files, layout limits
    // must not silently drop rows or invalidate JSON on the clipboard.
    let extent = if source_truncated {
        clipboard.truncate(displayed_end);
        TextPreviewExtent::SourceTruncated
    } else if displayed_end < clipboard.len() {
        TextPreviewExtent::DisplayTruncated
    } else {
        TextPreviewExtent::Complete
    };
    PreparedPreviewText {
        display: display.into(),
        clipboard,
        extent,
    }
}

fn normalize_preview_text(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    let mut chars = raw.chars().peekable();
    while let Some(ch) = chars.next() {
        match ch {
            '\r' => {
                let _ = chars.next_if_eq(&'\n');
                out.push('\n');
            }
            '\n' | '\t' => out.push(ch),
            c if c.is_control()
                || matches!(
                    c,
                    '\u{061C}'
                        | '\u{200E}'..='\u{200F}'
                        | '\u{2028}'..='\u{202E}'
                        | '\u{2066}'..='\u{2069}'
                ) => {}
            c => out.push(c),
        }
    }
    out
}

/// The returned offset belongs to the normalized UTF-8 input, before tab
/// expansion and soft breaks change its byte positions.
fn render_preview_text(text: &str, byte_limit: usize) -> (String, usize) {
    let mut display = String::with_capacity(text.len().min(byte_limit));
    let mut column = 0;
    for (offset, ch) in text.char_indices() {
        let start = display.len();
        let (glyph, count) = if ch == '\t' {
            (' ', TAB_WIDTH)
        } else {
            (ch, 1)
        };
        for _ in 0..count {
            let wrap = column == MAX_DISPLAY_LINE_CHARS && glyph != '\n';
            if display.len() + usize::from(wrap) + glyph.len_utf8() > byte_limit {
                // A tab and any wrap inside it must fit as one source character.
                display.truncate(start);
                return (display, offset);
            }
            if wrap {
                display.push('\n');
                column = 0;
            }
            display.push(glyph);
            column = if glyph == '\n' { 0 } else { column + 1 };
        }
    }
    (display, text.len())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct PreviewPosition {
    pub index: usize,
    pub total: usize,
}

/// Finds the active entry's position among previewable entries on the current page.
pub fn preview_position(entries: &[ReceiveEntry], file_id: &str) -> Option<PreviewPosition> {
    let mut index = None;
    let mut total = 0_usize;
    for entry in entries {
        if can_preview_entry(entry) {
            if entry.node_id == file_id {
                index = Some(total);
            }
            total += 1;
        }
    }
    index.map(|idx| PreviewPosition { index: idx, total })
}

/// Returns the adjacent previewable entry on the current page (`delta = -1` or `+1`).
pub fn adjacent_preview_entry<'a>(
    entries: &'a [ReceiveEntry],
    file_id: &str,
    delta: isize,
) -> Option<&'a ReceiveEntry> {
    let previewable: Vec<&ReceiveEntry> = entries
        .iter()
        .filter(|entry| can_preview_entry(entry))
        .collect();
    let current = previewable
        .iter()
        .position(|entry| entry.node_id == file_id)?;
    let target = current.checked_add_signed(delta)?;
    previewable.get(target).copied()
}

pub const fn oriented_dimensions_match(
    decoded_w: u32,
    decoded_h: u32,
    header_w: u32,
    header_h: u32,
) -> bool {
    (decoded_w == header_w && decoded_h == header_h)
        || (decoded_w == header_h && decoded_h == header_w)
}
