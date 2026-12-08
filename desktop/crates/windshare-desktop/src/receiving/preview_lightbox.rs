use super::{
    preview_controller::{ActiveReceivePreview, PreviewContent},
    preview_model::{PreviewOrigin, preview_position},
    preview_view::{fitted_preview_size, image_can_zoom_actual, preview_meta_caption},
    state::{EntryTransferBadge, host_entry_transfer_badge, transfer_to_entry_badge},
};
use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Language, Text, language},
    overlays::{OVERLAY_MARGIN, OVERLAY_PADDING},
};
use gpui::{App, Context, Div, ObjectFit, Window, div, img, prelude::*, px};
use std::sync::Arc;
use windshare_host::{
    Model, ReceiveEntry, ReceiveEntryKind, ReceiveSelection, ReceiveSession, ReceiveTransferKind,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

const LIGHTBOX_MAX_WIDTH: f32 = 900.;
const LIGHTBOX_CHROME_HEIGHT: f32 = 240.;
const LIGHTBOX_MIN_STAGE_HEIGHT: f32 = 240.;

impl Desktop {
    pub fn receive_preview_overlay_width(window: &Window) -> f32 {
        OVERLAY_MARGIN
            .mul_add(-2., f32::from(window.viewport_size().width))
            .clamp(360., LIGHTBOX_MAX_WIDTH)
    }

    pub fn receive_preview_overlay_title(&self, cx: &App) -> String {
        self.receive_ui.active_preview().map_or_else(
            || language(cx).text(Text::Preview).to_owned(),
            |preview| Language::safe_display_name(&preview.name),
        )
    }

    pub fn receive_preview_overlay_subtitle(&self) -> Option<String> {
        let meta = preview_meta_caption(self.receive_ui.active_preview()?);
        (!meta.is_empty()).then_some(meta)
    }

    pub fn receive_preview_lightbox(
        &self,
        theme: Theme,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let Some(preview) = self.receive_ui.active_preview() else {
            return column()
                .items_center()
                .py(px(40.))
                .child(theme.caption(locale.text(Text::PreviewSessionUnavailableError)));
        };
        let Runtime::Native(session_runtime) = &self.runtime else {
            return column();
        };
        let model = session_runtime.model(cx);
        let session = model.receive_session.as_ref();
        let stage_w = (OVERLAY_PADDING.mul_add(-2., Self::receive_preview_overlay_width(window))
            - 24.)
            .max(240.);
        let stage_h = (OVERLAY_MARGIN.mul_add(-2., f32::from(window.viewport_size().height))
            - LIGHTBOX_CHROME_HEIGHT)
            .max(LIGHTBOX_MIN_STAGE_HEIGHT);

        let body = Self::lightbox_stage_body(theme, session, preview, stage_w, stage_h, locale, cx);
        let footer =
            self.lightbox_footer(theme, model, session, preview, stage_w, stage_h, locale, cx);

        column().w_full().gap(px(16.)).child(body).child(footer)
    }

    #[allow(clippy::too_many_arguments)]
    fn lightbox_stage_body(
        theme: Theme,
        session: Option<&ReceiveSession>,
        preview: &ActiveReceivePreview,
        stage_w: f32,
        stage_h: f32,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        match &preview.content {
            PreviewContent::Loading { .. } => column()
                .w_full()
                .min_h(px(220.))
                .items_center()
                .justify_center()
                .gap(px(12.))
                .rounded(px(16.))
                .bg(theme.inset())
                .child(icon(Icon::Eye, 26.).text_color(Tone::Lavender.text(theme)))
                .child(theme.caption(locale.text(Text::LoadingPreview)))
                .child(
                    div()
                        .w(px(220.))
                        .child(theme.indeterminate_progress(Tone::Lavender, cx.reduce_motion())),
                ),
            PreviewContent::Image {
                image,
                width,
                height,
                ..
            } => {
                let (fit_w, fit_h) = fitted_preview_size(*width, *height, stage_w, stage_h);
                let can_zoom = image_can_zoom_actual(*width, *height, stage_w, stage_h);
                if can_zoom && preview.actual_size {
                    #[allow(clippy::cast_precision_loss)]
                    let (nat_w, nat_h) = ((*width).max(1) as f32, (*height).max(1) as f32);
                    div()
                        .w_full()
                        .h(px(stage_h))
                        .rounded(px(16.))
                        .bg(theme.inset())
                        .border_1()
                        .border_color(theme.border())
                        .overflow_hidden()
                        .child(
                            div()
                                .id(("lightbox-image-zoom", preview.generation))
                                .size_full()
                                .overflow_scroll()
                                .p(px(12.))
                                .cursor_pointer()
                                .on_click(cx.listener(|this, _, _, cx| {
                                    this.toggle_receive_preview_zoom(cx);
                                }))
                                .child(
                                    img(Arc::clone(image))
                                        .w(px(nat_w))
                                        .h(px(nat_h))
                                        .flex_shrink_0()
                                        .rounded(px(8.)),
                                ),
                        )
                } else {
                    div().w_full().child(
                        div()
                            .id(("lightbox-image-fit", preview.generation))
                            .w_full()
                            .min_h(px(220.))
                            .flex()
                            .items_center()
                            .justify_center()
                            .p(px(12.))
                            .rounded(px(16.))
                            .bg(theme.inset())
                            .border_1()
                            .border_color(theme.border())
                            .when(can_zoom, |el| {
                                el.cursor_pointer().on_click(cx.listener(|this, _, _, cx| {
                                    this.toggle_receive_preview_zoom(cx);
                                }))
                            })
                            .child(
                                img(Arc::clone(image))
                                    .w(px(fit_w))
                                    .h(px(fit_h))
                                    .rounded(px(10.))
                                    .object_fit(ObjectFit::Contain),
                            ),
                    )
                }
            }
            PreviewContent::Text {
                text, truncated, ..
            } => Self::preview_text_box(
                theme,
                ("lightbox-preview-text", preview.generation),
                text,
                *truncated,
                stage_h,
                locale,
            ),
            PreviewContent::Failed { reason } => session.map_or_else(
                || {
                    column()
                        .w_full()
                        .items_center()
                        .py(px(32.))
                        .gap(px(8.))
                        .rounded(px(16.))
                        .bg(theme.inset())
                        .child(theme.label(reason.message(locale), 15.))
                },
                |session| {
                    let entry = ReceiveEntry {
                        kind: ReceiveEntryKind::File,
                        node_id: preview.file_id.clone(),
                        name: preview.name.clone(),
                        canonical_path: preview.canonical_path.clone(),
                        size: preview.expected_size,
                        modified_at_ms: None,
                    };
                    Self::preview_error_card(
                        theme,
                        session,
                        &entry,
                        reason,
                        PreviewOrigin::ExplorerModal,
                        locale,
                        cx,
                    )
                },
            ),
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn lightbox_footer(
        &self,
        theme: Theme,
        model: &Model,
        session: Option<&ReceiveSession>,
        preview: &ActiveReceivePreview,
        stage_w: f32,
        stage_h: f32,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let nav = session
            .filter(|s| s.session_id == preview.session_id && !preview.is_inline())
            .and_then(|s| preview_position(&s.entries, &preview.file_id))
            .filter(|pos| pos.total > 1);
        let badge = self.lightbox_transfer_badge(model, session, preview);
        let can_zoom = matches!(
            &preview.content,
            PreviewContent::Image { width, height, .. }
                if image_can_zoom_actual(*width, *height, stage_w, stage_h)
        );
        let has_copy_text = matches!(
            &preview.content,
            PreviewContent::Text { copy_text, .. } if !copy_text.is_empty()
        );

        row()
            .w_full()
            .justify_between()
            .flex_wrap()
            .gap(px(12.))
            .pt(px(12.))
            .border_t_1()
            .border_color(theme.border())
            .child(nav.map_or_else(row, |pos| {
                row()
                    .gap(px(8.))
                    .child(
                        Button::new("preview-prev", locale.text(Text::PreviewPrevious))
                            .icon(Icon::ArrowLeft)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .disabled(pos.index == 0)
                            .on_press(cx.listener(|this, (), window, cx| {
                                this.navigate_receive_preview(-1, window, cx);
                            })),
                    )
                    .child(theme.caption(format!("{} / {}", pos.index + 1, pos.total)))
                    .child(
                        Button::new("preview-next", locale.text(Text::PreviewNext))
                            .icon(Icon::Arrow)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .disabled(pos.index + 1 >= pos.total)
                            .on_press(cx.listener(|this, (), window, cx| {
                                this.navigate_receive_preview(1, window, cx);
                            })),
                    )
            }))
            .child(
                row()
                    .gap(px(8.))
                    .when(can_zoom, |el| {
                        let (label, sym) = if preview.actual_size {
                            (Text::PreviewFitWindow, Icon::Restore)
                        } else {
                            (Text::PreviewActualSize, Icon::Expand)
                        };
                        el.child(
                            Button::new("preview-zoom-toggle", locale.text(label))
                                .icon(sym)
                                .style(ButtonStyle::Secondary)
                                .compact()
                                .on_press(cx.listener(|this, (), _, cx| {
                                    this.toggle_receive_preview_zoom(cx);
                                })),
                        )
                    })
                    .when(has_copy_text, |el| {
                        el.child(self.preview_copy_button(
                            "copy-lightbox-preview-text",
                            preview.generation,
                            ButtonStyle::Secondary,
                            locale,
                            cx,
                        ))
                    })
                    .child(Self::lightbox_primary_action(
                        session,
                        preview,
                        badge,
                        preview.is_inline()
                            && session.is_some_and(|s| s.single_file_source_changed),
                        locale,
                        cx,
                    )),
            )
    }

    fn lightbox_transfer_badge(
        &self,
        model: &Model,
        session: Option<&ReceiveSession>,
        preview: &ActiveReceivePreview,
    ) -> Option<EntryTransferBadge> {
        let session = session?;
        if preview.is_inline() {
            let transfer = self.find_inline_single_file_transfer(model, session)?;
            return transfer_to_entry_badge(transfer);
        }
        host_entry_transfer_badge(model, session, &preview.canonical_path)
    }

    fn lightbox_primary_action(
        session: Option<&ReceiveSession>,
        preview: &ActiveReceivePreview,
        badge: Option<EntryTransferBadge>,
        inline_source_changed: bool,
        locale: Language,
        cx: &Context<Self>,
    ) -> Button {
        if let Some(EntryTransferBadge::Downloaded { reveal_target }) = badge {
            return Button::new("preview-open-folder", locale.text(Text::OpenFolder))
                .icon(Icon::Folder)
                .style(ButtonStyle::Secondary)
                .compact()
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.reveal_received_path(&reveal_target, cx);
                }));
        }
        // Keep the footer action aligned with the preview card when either the
        // transfer state, the preview fetch, or the single-file session proved the source changed.
        if matches!(badge, Some(EntryTransferBadge::NeedsNewLink { .. }))
            || ((preview.is_source_changed() || inline_source_changed)
                && !matches!(badge, Some(EntryTransferBadge::Downloading)))
        {
            return Button::new("preview-new-link", locale.text(Text::NewLinkNeeded))
                .icon(Icon::Alert)
                .style(ButtonStyle::Secondary)
                .compact()
                .disabled(true)
                .tooltip(locale.text(Text::SourceChangedNeedsNewLink));
        }
        if let Some(EntryTransferBadge::Paused { operation_id }) = badge {
            let can_resume = session.is_some_and(ReceiveSession::can_download);
            let inline_origin = preview.is_inline();
            return Button::new("preview-resume", locale.text(Text::Resume))
                .icon(Icon::Play)
                .style(ButtonStyle::Primary)
                .compact()
                .disabled(!can_resume)
                .on_press(cx.listener(move |this, (), window, cx| {
                    if inline_origin {
                        this.resume_retained_from_stage(&operation_id, true, cx);
                        this.close_receive_preview_overlay_if_open(window, cx);
                    } else {
                        this.resume_entry_transfer(&operation_id, cx);
                    }
                }));
        }
        if let Some(EntryTransferBadge::NeedsRedownload { operation_id }) = badge {
            let can_redownload = session.is_some_and(ReceiveSession::can_download);
            let inline_origin = preview.is_inline();
            return Button::new("preview-redownload", locale.text(Text::Redownload))
                .icon(Icon::Refresh)
                .style(ButtonStyle::Primary)
                .compact()
                .disabled(!can_redownload)
                .on_press(cx.listener(move |this, (), window, cx| {
                    if inline_origin {
                        this.receive_ui.inline_transfer_op = Some(operation_id.clone());
                        this.redownload_native_receive(&operation_id, cx);
                        this.close_receive_preview_overlay_if_open(window, cx);
                    } else {
                        this.redownload_entry_transfer(&operation_id, cx);
                    }
                }));
        }
        let downloading = matches!(badge, Some(EntryTransferBadge::Downloading));
        let can_download = session.is_some_and(ReceiveSession::can_download) && !downloading;
        let session_id = preview.session_id.clone();
        let canonical_path = preview.canonical_path.clone();
        let name = preview.name.clone();
        let inline_origin = preview.is_inline();
        let dl_label = if downloading {
            locale.text(Text::DownloadingBadge)
        } else {
            locale.text(Text::DownloadFile)
        };

        Button::new("preview-download", dl_label)
            .icon(Icon::Download)
            .style(ButtonStyle::Primary)
            .compact()
            .disabled(!can_download)
            .on_press(cx.listener(move |this, (), window, cx| {
                if inline_origin {
                    this.start_native_receive_download(
                        session_id.clone(),
                        ReceiveSelection::Paths(vec![canonical_path.clone()]),
                        Some(name.clone()),
                        Some(ReceiveTransferKind::File),
                        true,
                        window,
                        cx,
                    );
                    this.close_receive_preview_overlay_if_open(window, cx);
                } else {
                    this.start_entry_quick_download(
                        session_id.clone(),
                        canonical_path.clone(),
                        name.clone(),
                        ReceiveTransferKind::File,
                        window,
                        cx,
                    );
                }
            }))
    }
}
