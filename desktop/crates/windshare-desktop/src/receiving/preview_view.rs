use super::{
    preview_controller::{ActiveReceivePreview, PreviewContent, PreviewFailureReason},
    preview_model::preview_position,
    state::EntryTransferBadge,
};
use crate::{
    desktop::Desktop,
    layout::FlowLayout,
    live::Runtime,
    localization::{Language, Text, language},
    overlays::{OVERLAY_MARGIN, OVERLAY_PADDING},
};
use gpui::{App, Context, Div, ObjectFit, SharedString, Window, div, img, prelude::*, px};
use std::sync::Arc;
use windshare_host::{
    Model, ReceiveEntry, ReceiveEntryKind, ReceivePreviewMode, ReceiveSelection, ReceiveSession,
    ReceiveTransferKind,
};
use windshare_ui::{Button, ButtonStyle, Icon, MONO_FONT, Theme, Tone, column, icon, row};

const INLINE_IMAGE_MAX_W: f32 = 620.;
const INLINE_IMAGE_MAX_H_ROOMY: f32 = 340.;
const INLINE_IMAGE_MAX_H_COMPACT: f32 = 250.;
const INLINE_TEXT_MAX_H_ROOMY: f32 = 300.;
const INLINE_TEXT_MAX_H_COMPACT: f32 = 220.;
const LIGHTBOX_MAX_WIDTH: f32 = 900.;
const LIGHTBOX_CHROME_HEIGHT: f32 = 240.;
const LIGHTBOX_MIN_STAGE_HEIGHT: f32 = 240.;

fn fitted_preview_size(width: u32, height: u32, max_w: f32, max_h: f32) -> (f32, f32) {
    #[allow(clippy::cast_precision_loss)]
    let w = width.max(1) as f32;
    #[allow(clippy::cast_precision_loss)]
    let h = height.max(1) as f32;
    let scale = (max_w / w).min(max_h / h).min(1.0);
    ((w * scale).max(1.0), (h * scale).max(1.0))
}

fn preview_meta_caption(preview: &ActiveReceivePreview) -> String {
    let size = preview
        .expected_size
        .or(match &preview.content {
            PreviewContent::Image { file_size, .. } | PreviewContent::Text { file_size, .. } => {
                Some(*file_size)
            }
            _ => None,
        })
        .map_or_default(Language::format_bytes);
    match &preview.content {
        PreviewContent::Image { width, height, .. } => {
            if size.is_empty() {
                format!("{width} × {height}")
            } else {
                format!("{size} · {width} × {height}")
            }
        }
        _ => size,
    }
}

impl Desktop {
    pub fn receive_preview_overlay_width(window: &Window) -> f32 {
        OVERLAY_MARGIN
            .mul_add(-2., f32::from(window.viewport_size().width))
            .clamp(360., LIGHTBOX_MAX_WIDTH)
    }

    pub fn receive_preview_overlay_title(&self, cx: &App) -> String {
        self.receive_ui.active_preview.as_ref().map_or_else(
            || language(cx).text(Text::Preview).to_owned(),
            |preview| Language::safe_display_name(&preview.name),
        )
    }

    pub fn receive_preview_overlay_subtitle(&self) -> Option<String> {
        let meta = preview_meta_caption(self.receive_ui.active_preview.as_ref()?);
        (!meta.is_empty()).then_some(meta)
    }

    pub(super) fn inline_single_file_preview(
        theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        preview: &ActiveReceivePreview,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let meta = preview_meta_caption(preview);
        let (max_img_h, max_text_h) = match layout {
            FlowLayout::Roomy => (INLINE_IMAGE_MAX_H_ROOMY, INLINE_TEXT_MAX_H_ROOMY),
            FlowLayout::Compact => (INLINE_IMAGE_MAX_H_COMPACT, INLINE_TEXT_MAX_H_COMPACT),
        };
        match &preview.content {
            PreviewContent::Loading { automatic } => {
                Self::inline_preview_loading(theme, *automatic, locale, cx)
            }
            PreviewContent::Image {
                image,
                width,
                height,
                ..
            } => {
                let (fit_w, fit_h) =
                    fitted_preview_size(*width, *height, INLINE_IMAGE_MAX_W, max_img_h);
                let bar_width = (fit_w + 22.).max(360.);
                column()
                    .w_full()
                    .items_center()
                    .gap(px(8.))
                    .child(
                        div()
                            .id("inline-preview-image-frame")
                            .flex()
                            .items_center()
                            .justify_center()
                            .p(px(10.))
                            .rounded(px(16.))
                            .bg(theme.inset())
                            .border_1()
                            .border_color(theme.border())
                            .cursor_pointer()
                            .on_click(cx.listener(|this, _, window, cx| {
                                this.expand_inline_receive_preview(window, cx);
                            }))
                            .child(
                                img(Arc::clone(image))
                                    .w(px(fit_w))
                                    .h(px(fit_h))
                                    .rounded(px(10.))
                                    .object_fit(ObjectFit::Contain),
                            ),
                    )
                    .child(Self::inline_preview_bar(
                        theme, meta, bar_width, true, locale, cx,
                    ))
            }
            PreviewContent::Text {
                text, truncated, ..
            } => column()
                .w_full()
                .max_w(px(640.))
                .gap(px(8.))
                .child(Self::preview_text_box(
                    theme,
                    "inline-preview-text",
                    text,
                    *truncated,
                    max_text_h,
                    locale,
                ))
                .child(Self::inline_preview_bar(
                    theme, meta, 640., true, locale, cx,
                )),
            PreviewContent::Failed { reason } => {
                Self::preview_error_card(theme, session, entry, reason, true, locale, cx)
            }
        }
    }

    fn inline_preview_loading(
        theme: Theme,
        automatic: bool,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let mut header = row()
            .gap(px(10.))
            .child(icon(Icon::Eye, 15.).text_color(Tone::Lavender.text(theme)))
            .child(theme.caption(locale.text(Text::LoadingPreview)));
        if !automatic {
            header = header.child(
                Button::new("cancel-inline-preview", locale.text(Text::Cancel))
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .on_press(cx.listener(|this, (), window, cx| {
                        this.hide_receive_preview(window, cx);
                    })),
            );
        }
        column()
            .w_full()
            .max_w(px(360.))
            .gap(px(8.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(12.))
            .bg(theme.inset())
            .child(header)
            .child(theme.indeterminate_progress(Tone::Lavender, cx.reduce_motion()))
    }

    fn inline_preview_bar(
        theme: Theme,
        meta: String,
        max_w: f32,
        allow_expand: bool,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        row()
            .w_full()
            .max_w(px(max_w))
            .justify_between()
            .flex_wrap()
            .gap(px(10.))
            .child(theme.caption(meta))
            .child(
                row()
                    .gap(px(6.))
                    .when(allow_expand, |el| {
                        el.child(
                            Button::new("expand-inline-preview", locale.text(Text::ExpandPreview))
                                .icon(Icon::Expand)
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .on_press(cx.listener(|this, (), window, cx| {
                                    this.expand_inline_receive_preview(window, cx);
                                })),
                        )
                    })
                    .child(
                        Button::new("hide-inline-preview", locale.text(Text::HidePreview))
                            .icon(Icon::Close)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .on_press(cx.listener(|this, (), window, cx| {
                                this.hide_receive_preview(window, cx);
                            })),
                    ),
            )
    }

    pub fn receive_preview_lightbox(
        &self,
        theme: Theme,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let Some(preview) = self.receive_ui.active_preview.as_ref() else {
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
        let footer = self.lightbox_footer(theme, model, session, preview, locale, cx);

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
                div()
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
                    .child(
                        img(Arc::clone(image))
                            .w(px(fit_w))
                            .h(px(fit_h))
                            .rounded(px(10.))
                            .object_fit(ObjectFit::Contain),
                    )
            }
            PreviewContent::Text {
                text, truncated, ..
            } => Self::preview_text_box(
                theme,
                "lightbox-preview-text",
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
                    Self::preview_error_card(theme, session, &entry, reason, false, locale, cx)
                },
            ),
        }
    }

    fn lightbox_footer(
        &self,
        theme: Theme,
        model: &Model,
        session: Option<&ReceiveSession>,
        preview: &ActiveReceivePreview,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let nav = session
            .filter(|s| s.session_id == preview.session_id && !preview.inline)
            .and_then(|s| preview_position(&s.entries, &preview.file_id))
            .filter(|pos| pos.total > 1);
        let badge = self
            .receive_ui
            .entry_transfer_badge(model, &preview.canonical_path);
        let downloading = badge == Some(EntryTransferBadge::Downloading);
        let downloaded = badge == Some(EntryTransferBadge::Downloaded);
        let can_download = session.is_some_and(ReceiveSession::can_download) && !downloading;

        let session_id = preview.session_id.clone();
        let canonical_path = preview.canonical_path.clone();
        let name = preview.name.clone();
        let inline_origin = preview.inline;
        let dl_label = if downloading {
            locale.text(Text::DownloadingBadge)
        } else if downloaded {
            locale.text(Text::DownloadedBadge)
        } else {
            locale.text(Text::DownloadFile)
        };
        let dl_icon = if downloaded {
            Icon::Check
        } else {
            Icon::Download
        };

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
                Button::new("preview-download", dl_label)
                    .icon(dl_icon)
                    .style(if downloaded {
                        ButtonStyle::Secondary
                    } else {
                        ButtonStyle::Primary
                    })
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
                                cx,
                            );
                            this.close_receive_preview_overlay_if_open(window, cx);
                        } else {
                            this.start_entry_quick_download(
                                session_id.clone(),
                                canonical_path.clone(),
                                name.clone(),
                                ReceiveTransferKind::File,
                                cx,
                            );
                        }
                    })),
            )
    }

    fn preview_text_box(
        theme: Theme,
        id: &'static str,
        text: &SharedString,
        truncated: bool,
        max_h: f32,
        locale: Language,
    ) -> Div {
        let content_view = if text.is_empty() {
            div()
                .py(px(28.))
                .flex()
                .justify_center()
                .child(theme.caption(locale.text(Text::PreviewEmptyFile)))
                .into_any_element()
        } else {
            div()
                .font_family(MONO_FONT)
                .text_size(px(13.))
                .line_height(px(20.))
                .text_color(theme.text())
                .child(text.clone())
                .into_any_element()
        };
        column()
            .w_full()
            .rounded(px(14.))
            .bg(theme.inset())
            .border_1()
            .border_color(theme.border())
            .overflow_hidden()
            .child(
                div()
                    .id(id)
                    .w_full()
                    .max_h(px(max_h))
                    .overflow_y_scroll()
                    .p(px(16.))
                    .child(content_view),
            )
            .when(truncated, |col| {
                col.child(
                    row()
                        .px(px(16.))
                        .py(px(8.))
                        .border_t_1()
                        .border_color(theme.border())
                        .child(theme.caption(locale.text(Text::PreviewTruncatedNote))),
                )
            })
    }

    fn preview_error_card(
        theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        reason: &PreviewFailureReason,
        inline: bool,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let session_id = session.session_id.clone();
        let retry_entry = entry.clone();
        column()
            .w_full()
            .max_w(px(560.))
            .items_center()
            .gap(px(10.))
            .px(px(20.))
            .py(px(24.))
            .rounded(px(16.))
            .bg(theme.inset())
            .border_1()
            .border_color(theme.border())
            .child(icon(Icon::Alert, 24.).text_color(Tone::Rose.text(theme)))
            .child(
                theme
                    .label(reason.message(locale), 15.)
                    .text_center()
                    .text_color(Tone::Rose.text(theme)),
            )
            .child(
                theme
                    .caption(locale.text(Text::PreviewDownloadFallbackHint))
                    .text_center(),
            )
            .child(
                row()
                    .gap(px(8.))
                    .pt(px(4.))
                    .child(
                        Button::new("retry-receive-preview", locale.text(Text::Retry))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Secondary)
                            .compact()
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.start_receive_preview(
                                    session_id.clone(),
                                    &retry_entry,
                                    ReceivePreviewMode::Manual,
                                    inline,
                                    window,
                                    cx,
                                );
                                cx.notify();
                            })),
                    )
                    .when(inline, |el| {
                        el.child(
                            Button::new("dismiss-inline-preview", locale.text(Text::HidePreview))
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .on_press(cx.listener(|this, (), window, cx| {
                                    this.hide_receive_preview(window, cx);
                                })),
                        )
                    }),
            )
    }
}
