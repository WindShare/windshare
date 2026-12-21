pub use super::selection::{
    BuiltSelection, EntrySelectionState, PageSelectionView, SelectionState, SelectionSummary,
};
pub use super::transfer_binding::{
    EntryTransferBadge, find_inline_single_file_transfer, host_entry_transfer_badge,
    host_entry_transfer_badges, reconcile_inline_single_file_op, transfer_to_entry_badge,
};
use super::{
    preview_controller::{ActiveReceivePreview, drop_preview_image},
    progress_motion::TransferPresentationState,
    selection::SelectionLimitExceeded,
};
use crate::localization::{Language, Text};
use gpui::{App, AppContext, Context, Entity, FocusHandle, Task, Window};
use std::{collections::HashSet, path::Path, time::Duration};
use windshare_host::{
    DownloadOrigin, Model, ReceiveContentPath, ReceiveEntry, ReceiveSession, ReceiveTransfer,
    ReceiveTransferState,
};
use windshare_ui::{Icon, Input, Tone};

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;

/// Latin-column display width threshold above which truncated item names show a full-name tooltip.
pub const LONG_NAME_TOOLTIP_COLUMNS: usize = 20;
/// Latin-column display width threshold above which truncated headings/dialog titles show a tooltip.
pub const LONG_TITLE_TOOLTIP_COLUMNS: usize = 24;
/// Grace delay before revealing in-place browse loading chrome so fast LAN transitions never flash.
pub const BROWSE_LOADING_REVEAL_DELAY: Duration = Duration::from_millis(220);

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
            saved_bytes: transfer.display_bytes(),
            share_instance: transfer.share_instance.clone(),
        }
    }

    /// Reports whether the guided resume target is still waiting to be resumed.
    /// Clears once the transfer starts, completes, runs elsewhere, requires
    /// attention, or can no longer continue on its original share link.
    pub fn is_waiting_in(&self, receives: &[ReceiveTransfer]) -> bool {
        receives.iter().any(|transfer| {
            transfer.operation_id == self.operation_id
                && !transfer.is_active()
                && !transfer.external_running
                && transfer.state != ReceiveTransferState::Completed
                && !transfer.continuation.cannot_continue_on_link()
                && transfer.attention.is_empty()
                && !transfer.has_output_cleanup_error()
        })
    }
}

#[derive(Clone, Copy)]
pub(super) enum SelectionAction<'a> {
    ToggleEntry(&'a ReceiveEntry),
    TogglePage,
    SelectPage,
}

pub struct ReceiveUiState {
    pub key_input: Entity<Input>,
    pub resume_focus: FocusHandle,
    session_id: String,
    selection: SelectionState,
    dismissed_dock_ops: HashSet<String>,
    pub pending_resume: Option<PendingResumeTarget>,
    pending_resume_focused_session: Option<String>,
    pub inline_transfer_op: Option<String>,
    active_preview: Option<ActiveReceivePreview>,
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
                .trimmed()
                .placeholder(locale.text(Text::DecryptionKeyPlaceholder))
                .accent(Tone::Lavender)
                .password()
        });
        Self {
            key_input,
            resume_focus: cx.focus_handle(),
            session_id: String::new(),
            selection: SelectionState::default(),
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

    pub(super) const fn active_preview(&self) -> Option<&ActiveReceivePreview> {
        self.active_preview.as_ref()
    }

    pub(super) const fn active_preview_mut(&mut self) -> Option<&mut ActiveReceivePreview> {
        self.active_preview.as_mut()
    }

    /// Replaces the active preview atomically without exposing a `None` gap
    /// between lightbox navigations or retries.
    pub(super) fn replace_preview(
        &mut self,
        next: ActiveReceivePreview,
        window: Option<&mut Window>,
        cx: &mut App,
    ) {
        if let Some(previous) = self.active_preview.replace(next) {
            drop_preview_image(&previous, window, cx);
        }
    }

    /// Clears only the preview payload inside `ReceiveUiState`.
    /// Callers outside `preview_controller` must go through `Desktop::clear_receive_preview`
    /// so `Overlay::ReceivePreview` can never be stranded without a backing preview.
    pub(super) fn take_preview(&mut self, window: Option<&mut Window>, cx: &mut App) -> bool {
        if let Some(previous) = self.active_preview.take() {
            drop_preview_image(&previous, window, cx);
            return true;
        }
        false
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

    pub fn reconcile_transfer_bindings(&mut self, previous: &Model, current: &Model) {
        self.undismiss_active_dock_transfers(current);
        // A reused task may finish before we see even one active snapshot. Prefer the
        // receipt over matching by share when several destinations have the same file.
        for (session_id, transfer_id) in current
            .action_events
            .accepted_downloads_since(&previous.action_events)
        {
            if let Some(session) = &current.receive_session
                && session.session_id == session_id
            {
                self.undismiss_dock_transfer(transfer_id);
                if session.single_file.is_some()
                    && current
                        .receives
                        .iter()
                        .any(|task| task.operation_id == transfer_id)
                {
                    self.inline_transfer_op = Some(transfer_id.to_owned());
                }
            }
        }
        self.inline_transfer_op =
            reconcile_inline_single_file_op(self.inline_transfer_op.as_deref(), previous, current);
    }

    pub(super) fn transfer_launch(&self, transfer_id: &str) -> windshare_host::TransferLaunch {
        windshare_host::TransferLaunch::from_receive(transfer_id, &self.session_id)
    }

    pub(super) fn owns_launch(&self, launch: &windshare_host::TransferLaunch) -> bool {
        matches!(&launch.context, windshare_host::LaunchContext::Receive { session_id } if *session_id == self.session_id)
    }

    pub(crate) fn selection_identity(&self) -> (&str, u64) {
        (&self.session_id, self.selection.revision())
    }

    pub fn sync_session(&mut self, session_id: Option<&str>) -> bool {
        let next = session_id.unwrap_or_default();
        if self.session_id != next {
            self.session_id.clear();
            self.session_id.push_str(next);
            self.selection.clear();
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

    fn undismiss_active_dock_transfers(&mut self, model: &Model) {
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

    pub(super) fn change_selection(
        &mut self,
        session: &ReceiveSession,
        action: SelectionAction<'_>,
    ) -> Result<(), SelectionLimitExceeded> {
        let ancestry = session.ancestry_ids();
        match action {
            SelectionAction::ToggleEntry(entry) => self.selection.toggle(entry, &ancestry),
            SelectionAction::TogglePage => self.selection.toggle_page(&session.entries, &ancestry),
            SelectionAction::SelectPage => self.selection.select_page(&session.entries, &ancestry),
        }
    }

    pub fn resolve_session_page_selection(&self, session: &ReceiveSession) -> PageSelectionView {
        if self.selection.is_empty() || session.entries.is_empty() {
            return PageSelectionView::unselected();
        }
        let ancestry = session.ancestry_ids();
        self.selection.resolve_page(&session.entries, &ancestry)
    }

    pub fn selection_summary(&self) -> SelectionSummary {
        self.selection.summary()
    }

    pub(super) fn checked_download(&self) -> Option<(BuiltSelection, DownloadOrigin)> {
        let selection = self.selection.build_selection()?;
        let origin = DownloadOrigin::Checked {
            revision: self.selection.revision(),
        };
        Some((selection, origin))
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
