use super::preview_model::{
    AUTO_PREVIEW_TIMEOUT_MS, DownloadPreviewAction, OverlayDismissAction, PreviewLoadState,
    PreviewOrigin, adjacent_preview_entry, can_expand_inline_preview, download_preview_action,
    file_preview_capability, oriented_dimensions_match, preview_overlay_dismiss_action,
    sanitize_copy_text, sanitize_preview_text, should_clear_inline_preview_on_source_drift,
};
use super::preview_payload_guard::validate_image_payload_before_decode;
use crate::{
    desktop::Desktop,
    flow_state::{CopyFeedback, CopyTarget},
    live::Runtime,
    localization::{Language, Text},
    model::Overlay,
};
use gpui::{
    App, ClipboardItem, Context, Image, ImageFormat, RenderImage, SharedString, SvgRenderer, Window,
};
use std::{sync::Arc, time::Duration};
use windshare_host::{
    Failure, PreviewCancelToken, ReceiveEntry, ReceivePreviewData, ReceivePreviewError,
    ReceivePreviewImageFormat, ReceivePreviewMode, ReceivePreviewRequest,
};

#[cfg(test)]
#[path = "preview_controller_tests.rs"]
mod tests;

pub struct CancelOnDrop(PreviewCancelToken);

impl Drop for CancelOnDrop {
    fn drop(&mut self) {
        self.0.cancel();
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
            Self::Host(failure) => locale.failure_message(failure),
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

pub enum PreviewContent {
    Loading {
        automatic: bool,
    },
    Image {
        image: Arc<RenderImage>,
        width: u32,
        height: u32,
        file_size: u64,
    },
    Text {
        text: SharedString,
        copy_text: SharedString,
        file_size: u64,
        truncated: bool,
    },
    Failed {
        reason: PreviewFailureReason,
    },
}

pub struct ActiveReceivePreview {
    pub session_id: String,
    pub file_id: String,
    pub canonical_path: String,
    pub name: String,
    pub expected_size: Option<u64>,
    pub origin: PreviewOrigin,
    pub actual_size: bool,
    pub generation: u64,
    pub content: PreviewContent,
    _cancel: CancelOnDrop,
    task: Option<gpui::Task<()>>,
}

impl ActiveReceivePreview {
    pub fn matches_file(&self, session_id: &str, file_id: &str) -> bool {
        self.session_id == session_id && self.file_id == file_id
    }

    pub const fn is_inline(&self) -> bool {
        self.origin.is_inline()
    }

    pub(super) const fn load_state(&self) -> PreviewLoadState {
        match &self.content {
            PreviewContent::Loading { automatic } => PreviewLoadState::Loading {
                automatic: *automatic,
            },
            PreviewContent::Image { .. } | PreviewContent::Text { .. } => PreviewLoadState::Ready,
            PreviewContent::Failed { reason } => PreviewLoadState::Failed {
                source_changed: reason.is_source_changed(),
            },
        }
    }

    pub const fn is_source_changed(&self) -> bool {
        matches!(
            &self.content,
            PreviewContent::Failed { reason } if reason.is_source_changed()
        )
    }

    pub fn render_image(&self) -> Option<Arc<RenderImage>> {
        if let PreviewContent::Image { image, .. } = &self.content {
            Some(Arc::clone(image))
        } else {
            None
        }
    }
}

pub fn drop_preview_image(
    preview: &ActiveReceivePreview,
    window: Option<&mut Window>,
    cx: &mut App,
) {
    if let Some(image) = preview.render_image() {
        cx.drop_image(image, window);
    }
}

enum DecodedPreview {
    Image {
        image: Arc<RenderImage>,
        width: u32,
        height: u32,
        file_size: u64,
    },
    Text {
        text: SharedString,
        copy_text: SharedString,
        file_size: u64,
        truncated: bool,
    },
}

enum FetchOutcome {
    Ready(DecodedPreview),
    Cancelled,
    Deferred,
    Failed(PreviewFailureReason),
}

const fn to_gpui_image_format(format: ReceivePreviewImageFormat) -> ImageFormat {
    match format {
        ReceivePreviewImageFormat::Png => ImageFormat::Png,
        ReceivePreviewImageFormat::Jpeg => ImageFormat::Jpeg,
        ReceivePreviewImageFormat::Webp => ImageFormat::Webp,
        ReceivePreviewImageFormat::Gif => ImageFormat::Gif,
    }
}

fn fetch_and_decode_preview(
    controller: &windshare_host::Controller,
    request: &ReceivePreviewRequest,
    cancel: &PreviewCancelToken,
    svg_renderer: SvgRenderer,
) -> FetchOutcome {
    match controller.fetch_receive_preview(request, cancel) {
        Ok(ReceivePreviewData::Image {
            format,
            file_size,
            width,
            height,
            bytes,
        }) => decode_image_payload(format, file_size, width, height, bytes, svg_renderer),
        Ok(ReceivePreviewData::Text {
            file_size,
            truncated,
            text,
        }) => {
            let copy_text = sanitize_copy_text(&text);
            let clean = sanitize_preview_text(&text);
            FetchOutcome::Ready(DecodedPreview::Text {
                text: SharedString::from(clean.text),
                copy_text: SharedString::from(copy_text),
                file_size,
                truncated,
            })
        }
        Err(error) => map_preview_error(error),
    }
}

fn map_preview_error(error: ReceivePreviewError) -> FetchOutcome {
    match error {
        ReceivePreviewError::Cancelled => FetchOutcome::Cancelled,
        ReceivePreviewError::Deferred => FetchOutcome::Deferred,
        ReceivePreviewError::Unsupported => FetchOutcome::Failed(PreviewFailureReason::Unsupported),
        ReceivePreviewError::TooLarge => FetchOutcome::Failed(PreviewFailureReason::TooLarge),
        ReceivePreviewError::RevisionChanged => {
            FetchOutcome::Failed(PreviewFailureReason::RevisionChanged)
        }
        ReceivePreviewError::Corrupt => FetchOutcome::Failed(PreviewFailureReason::Corrupt),
        ReceivePreviewError::SessionUnavailable => {
            FetchOutcome::Failed(PreviewFailureReason::SessionUnavailable)
        }
        ReceivePreviewError::Failed(failure) => {
            // Normalize any source-changed host failure into the canonical RevisionChanged
            // variant so preview cards and download actions never disagree on link viability.
            if failure.code == "receive_needs_new_link"
                || failure.engine_code.as_deref() == Some("source_changed")
            {
                FetchOutcome::Failed(PreviewFailureReason::RevisionChanged)
            } else {
                FetchOutcome::Failed(PreviewFailureReason::Host(*failure))
            }
        }
    }
}

fn decode_image_payload(
    format: ReceivePreviewImageFormat,
    file_size: u64,
    header_w: u32,
    header_h: u32,
    bytes: Vec<u8>,
    svg_renderer: SvgRenderer,
) -> FetchOutcome {
    if let Err(reason) = validate_image_payload_before_decode(format, &bytes, header_w, header_h) {
        tracing::warn!(
            event = "desktop.preview_payload_precheck_rejected",
            ?format,
            reason,
            header_w,
            header_h,
            bytes = bytes.len(),
        );
        return FetchOutcome::Failed(PreviewFailureReason::Corrupt);
    }
    let decoded =
        match Image::from_bytes(to_gpui_image_format(format), bytes).to_image_data(svg_renderer) {
            Ok(image) => image,
            Err(error) => {
                tracing::warn!(event = "desktop.preview_decode_failed", %error);
                return FetchOutcome::Failed(PreviewFailureReason::Corrupt);
            }
        };
    let size = decoded.size(0);
    let Ok(width) = u32::try_from(size.width.0) else {
        return FetchOutcome::Failed(PreviewFailureReason::Corrupt);
    };
    let Ok(height) = u32::try_from(size.height.0) else {
        return FetchOutcome::Failed(PreviewFailureReason::Corrupt);
    };
    if width == 0 || height == 0 || !oriented_dimensions_match(width, height, header_w, header_h) {
        return FetchOutcome::Failed(PreviewFailureReason::Corrupt);
    }
    FetchOutcome::Ready(DecodedPreview::Image {
        image: decoded,
        width,
        height,
        file_size,
    })
}

impl Desktop {
    pub fn open_receive_preview_lightbox(
        &mut self,
        session_id: String,
        entry: &ReceiveEntry,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.start_receive_preview(
            session_id,
            entry,
            ReceivePreviewMode::Manual,
            PreviewOrigin::ExplorerModal,
            window,
            cx,
        ) {
            return;
        }
        if !self.has_receive_preview_overlay() {
            self.open_overlay(Overlay::ReceivePreview, window, cx);
        }
        cx.notify();
    }

    pub fn expand_inline_receive_preview(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let Some(active) = self.receive_ui.active_preview_mut() else {
            return;
        };
        if !can_expand_inline_preview(active.origin, active.load_state()) {
            return;
        }
        active.actual_size = false;
        if !self.has_receive_preview_overlay() {
            self.open_overlay(Overlay::ReceivePreview, window, cx);
            cx.notify();
        }
    }

    pub fn copy_active_preview_text(&mut self, cx: &mut Context<Self>) {
        let Some((generation, copy_text)) = self.receive_ui.active_preview().and_then(|active| {
            if let PreviewContent::Text { copy_text, .. } = &active.content
                && !copy_text.is_empty()
            {
                Some((active.generation, copy_text.to_string()))
            } else {
                None
            }
        }) else {
            return;
        };
        let bytes = copy_text.len();
        cx.write_to_clipboard(ClipboardItem::new_string(copy_text));
        let revision = self.next_operation();
        self.copy_feedback = CopyFeedback::Copied {
            target: CopyTarget::ReceivePreviewText { generation },
            revision,
        };
        tracing::info!(
            event = "desktop.receive_preview_text_copied",
            session = std::process::id(),
            generation,
            bytes,
        );
        Self::schedule_copy_feedback_reset(revision, cx);
        cx.notify();
    }

    pub fn toggle_receive_preview_zoom(&mut self, cx: &mut Context<Self>) {
        let Some(active) = self.receive_ui.active_preview_mut() else {
            return;
        };
        if matches!(active.content, PreviewContent::Image { .. }) {
            active.actual_size = !active.actual_size;
            cx.notify();
        }
    }

    pub fn start_single_file_preview(
        &mut self,
        session_id: String,
        entry: &ReceiveEntry,
        mode: ReceivePreviewMode,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.start_receive_preview(
            session_id,
            entry,
            mode,
            PreviewOrigin::InlineSingleFile,
            window,
            cx,
        ) {
            cx.notify();
        }
    }

    /// Single teardown entry point for clearing `active_preview` so
    /// `Overlay::ReceivePreview` can never remain open without a backing preview.
    pub(super) fn clear_receive_preview(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let _ = self.receive_ui.take_preview(Some(window), cx);
        let _ = self.dismiss_receive_preview_overlay(window, cx);
    }

    pub(super) fn yield_loading_receive_preview_for_download(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(preview) = self.receive_ui.active_preview() else {
            return;
        };
        let load_state = preview.load_state();
        if download_preview_action(load_state) != DownloadPreviewAction::ClearAndCloseOverlay {
            return;
        }
        let origin = preview.origin;
        let generation = preview.generation;
        let closed_overlay = self.has_receive_preview_overlay();
        self.clear_receive_preview(window, cx);
        cx.notify();
        tracing::info!(
            event = "desktop.receive_preview_yielded_to_download",
            session = std::process::id(),
            generation,
            origin = ?origin,
            load_state = ?load_state,
            closed_overlay,
        );
    }

    /// Drops stale inline non-drift preview failure cards (and optionally an in-flight
    /// loading preview) once the host confirms single-file source drift, while preserving
    /// already-decoded media previews and canonical revision-changed failure cards.
    pub(super) fn clear_non_ready_inline_receive_preview(
        &mut self,
        clear_loading: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.receive_ui.active_preview().is_some_and(|preview| {
            should_clear_inline_preview_on_source_drift(
                preview.origin,
                preview.load_state(),
                clear_loading,
            )
        }) {
            self.clear_receive_preview(window, cx);
        }
    }

    pub fn hide_receive_preview(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.clear_receive_preview(window, cx);
        cx.notify();
    }

    pub fn close_receive_preview_overlay_if_open(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let _ = self.dismiss_receive_preview_overlay(window, cx);
    }

    pub fn navigate_receive_preview(
        &mut self,
        delta: isize,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some((session_id, next_entry)) = self.adjacent_lightbox_entry(delta, cx) else {
            return;
        };
        if self.start_receive_preview(
            session_id,
            &next_entry,
            ReceivePreviewMode::Manual,
            PreviewOrigin::ExplorerModal,
            window,
            cx,
        ) {
            cx.notify();
        }
    }

    fn adjacent_lightbox_entry(&self, delta: isize, cx: &App) -> Option<(String, ReceiveEntry)> {
        let active = self.receive_ui.active_preview()?;
        let Runtime::Native(session_runtime) = &self.runtime else {
            return None;
        };
        let session = session_runtime.model(cx).receive_session.as_ref()?;
        if session.session_id != active.session_id {
            return None;
        }
        let target = adjacent_preview_entry(&session.entries, &active.file_id, delta)?;
        Some((session.session_id.clone(), target.clone()))
    }

    pub(super) fn start_receive_preview(
        &mut self,
        session_id: String,
        entry: &ReceiveEntry,
        mode: ReceivePreviewMode,
        origin: PreviewOrigin,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        let Runtime::Native(session_runtime) = &self.runtime else {
            return false;
        };
        let controller = session_runtime.controller(cx).clone();
        let capability = file_preview_capability(&entry.name, entry.size);
        let request = ReceivePreviewRequest {
            session_id: session_id.clone(),
            file_id: entry.node_id.clone(),
            expected_size: entry.size,
            mode,
            allow_text: mode == ReceivePreviewMode::Manual && capability.allows_text(),
        };
        let generation = self.receive_ui.next_preview_generation();
        let cancel = PreviewCancelToken::new();
        let worker_cancel = cancel.clone();
        let timeout_cancel = cancel.clone();
        let svg_renderer = cx.svg_renderer();
        let automatic = mode == ReceivePreviewMode::AutoPhoto;

        tracing::info!(
            event = "desktop.receive_preview_started",
            session = std::process::id(),
            receive_session = %session_id,
            mode = ?mode,
            origin = ?origin,
            generation,
        );

        let task = cx.spawn_in(window, async move |view, cx| {
            let timeout_task = automatic.then(|| {
                let timer_bg = cx.background_executor().clone();
                cx.background_executor().spawn(async move {
                    timer_bg
                        .timer(Duration::from_millis(AUTO_PREVIEW_TIMEOUT_MS))
                        .await;
                    timeout_cancel.cancel();
                })
            });
            let outcome = cx
                .background_executor()
                .spawn(async move {
                    fetch_and_decode_preview(&controller, &request, &worker_cancel, svg_renderer)
                })
                .await;
            drop(timeout_task);

            let _ = view.update_in(cx, |this, window, cx| {
                this.finish_receive_preview(generation, automatic, outcome, window, cx);
            });
        });

        self.receive_ui.replace_preview(
            ActiveReceivePreview {
                session_id,
                file_id: entry.node_id.clone(),
                canonical_path: entry.canonical_path.clone(),
                name: entry.name.clone(),
                expected_size: entry.size,
                origin,
                actual_size: false,
                generation,
                content: PreviewContent::Loading { automatic },
                _cancel: CancelOnDrop(cancel),
                task: Some(task),
            },
            Some(window),
            cx,
        );
        true
    }

    fn finish_receive_preview(
        &mut self,
        generation: u64,
        automatic: bool,
        outcome: FetchOutcome,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let matches = self
            .receive_ui
            .active_preview()
            .is_some_and(|active| active.generation == generation);
        if !matches {
            if let FetchOutcome::Ready(DecodedPreview::Image { image, .. }) = outcome {
                cx.drop_image(image, Some(window));
            }
            return;
        }

        match outcome {
            FetchOutcome::Ready(DecodedPreview::Image {
                image,
                width,
                height,
                file_size,
            }) => {
                if let Some(active) = self.receive_ui.active_preview_mut() {
                    active.content = PreviewContent::Image {
                        image,
                        width,
                        height,
                        file_size,
                    };
                    active.task = None;
                }
            }
            FetchOutcome::Ready(DecodedPreview::Text {
                text,
                copy_text,
                file_size,
                truncated,
            }) => {
                if let Some(active) = self.receive_ui.active_preview_mut() {
                    active.content = PreviewContent::Text {
                        text,
                        copy_text,
                        file_size,
                        truncated,
                    };
                    active.task = None;
                }
            }
            FetchOutcome::Cancelled | FetchOutcome::Deferred => {
                let closed_overlay = self.has_receive_preview_overlay();
                self.clear_receive_preview(window, cx);
                if closed_overlay {
                    tracing::info!(
                        event = "desktop.receive_preview_overlay_closed_on_settlement",
                        session = std::process::id(),
                        generation,
                        automatic,
                    );
                }
            }
            FetchOutcome::Failed(reason) if automatic && reason.suppresses_auto_preview_error() => {
                tracing::debug!(event = "desktop.auto_preview_deferred", generation, ?reason);
                self.clear_receive_preview(window, cx);
            }
            FetchOutcome::Failed(reason) => {
                let source_changed = reason.is_source_changed();
                tracing::warn!(
                    event = "desktop.receive_preview_failed",
                    generation,
                    automatic,
                    source_changed,
                    ?reason,
                );
                if let Some(active) = self.receive_ui.active_preview_mut() {
                    active.content = PreviewContent::Failed { reason };
                    active.task = None;
                }
            }
        }
        cx.notify();
    }

    pub(crate) fn on_receive_preview_overlay_closed(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.receive_ui.active_preview().is_some_and(|preview| {
            preview_overlay_dismiss_action(preview.origin) == OverlayDismissAction::ClearPreview
        }) {
            let _ = self.receive_ui.take_preview(Some(window), cx);
        }
    }

    pub(crate) fn clear_modal_receive_preview_on_navigate(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.on_receive_preview_overlay_closed(window, cx);
    }

    pub(crate) fn handle_receive_preview_key(
        &mut self,
        key: &gpui::Keystroke,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        let on_preview = matches!(
            self.overlays.last().map(|frame| &frame.content),
            Some(Overlay::ReceivePreview)
        );
        if !on_preview {
            return false;
        }
        let command = (key.modifiers.control || key.modifiers.platform)
            && !key.modifiers.alt
            && !key.modifiers.shift;
        if command && key.key == "c" {
            let has_text = self.receive_ui.active_preview().is_some_and(|p| {
                matches!(&p.content, PreviewContent::Text { copy_text, .. } if !copy_text.is_empty())
            });
            if has_text {
                self.copy_active_preview_text(cx);
                return true;
            }
            return false;
        }
        if key.modifiers.control
            || key.modifiers.alt
            || key.modifiers.platform
            || key.modifiers.shift
        {
            return false;
        }
        let delta = match key.key.as_str() {
            "left" => -1,
            "right" => 1,
            _ => return false,
        };
        self.navigate_receive_preview(delta, window, cx);
        true
    }
}
