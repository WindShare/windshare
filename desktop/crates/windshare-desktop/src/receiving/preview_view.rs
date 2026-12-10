use super::{
    preview_controller::{ActiveReceivePreview, PreviewContent, PreviewFailureReason},
    preview_model::PreviewOrigin,
};
use crate::{
    desktop::Desktop,
    layout::FlowLayout,
    localization::{Language, Text, format_bytes, language},
};
use gpui::{Context, Div, ElementId, ObjectFit, SharedString, div, img, prelude::*, px};
use std::sync::Arc;
use windshare_host::{ReceiveEntry, ReceivePreviewMode, ReceiveSession};
use windshare_ui::{Button, ButtonStyle, Icon, MONO_FONT, Theme, Tone, column, icon, row};

const INLINE_IMAGE_MAX_W: f32 = 620.;
const INLINE_IMAGE_MAX_H_ROOMY: f32 = 340.;
const INLINE_IMAGE_MAX_H_COMPACT: f32 = 250.;
const INLINE_TEXT_MAX_H_ROOMY: f32 = 300.;
const INLINE_TEXT_MAX_H_COMPACT: f32 = 220.;

pub(super) fn fitted_preview_size(width: u32, height: u32, max_w: f32, max_h: f32) -> (f32, f32) {
    #[allow(clippy::cast_precision_loss)]
    let w = width.max(1) as f32;
    #[allow(clippy::cast_precision_loss)]
    let h = height.max(1) as f32;
    let scale = (max_w / w).min(max_h / h).min(1.0);
    ((w * scale).max(1.0), (h * scale).max(1.0))
}

pub(super) fn image_can_zoom_actual(width: u32, height: u32, max_w: f32, max_h: f32) -> bool {
    let (fit_w, fit_h) = fitted_preview_size(width, height, max_w, max_h);
    #[allow(clippy::cast_precision_loss)]
    let (nat_w, nat_h) = (width.max(1) as f32, height.max(1) as f32);
    nat_w > fit_w + 1.0 || nat_h > fit_h + 1.0
}

pub(super) fn preview_meta_caption(preview: &ActiveReceivePreview) -> String {
    let size = preview
        .expected_size
        .or(match &preview.content {
            PreviewContent::Image { file_size, .. } | PreviewContent::Text { file_size, .. } => {
                Some(*file_size)
            }
            _ => None,
        })
        .map_or_default(format_bytes);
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
    pub(super) fn inline_single_file_preview(
        &self,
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
                    .child(self.inline_preview_bar(theme, meta, bar_width, true, None, locale, cx))
            }
            PreviewContent::Text {
                text,
                copy_text,
                truncated,
                ..
            } => column()
                .w_full()
                .max_w(px(640.))
                .gap(px(8.))
                .child(Self::preview_text_box(
                    theme,
                    ("inline-preview-text", preview.generation),
                    text,
                    *truncated,
                    max_text_h,
                    locale,
                ))
                .child(self.inline_preview_bar(
                    theme,
                    meta,
                    640.,
                    true,
                    (!copy_text.is_empty()).then_some(preview.generation),
                    locale,
                    cx,
                )),
            PreviewContent::Failed { reason } => Self::preview_error_card(
                theme,
                session,
                entry,
                reason,
                PreviewOrigin::InlineSingleFile,
                locale,
                cx,
            ),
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

    #[allow(clippy::too_many_arguments)]
    fn inline_preview_bar(
        &self,
        theme: Theme,
        meta: String,
        max_w: f32,
        allow_expand: bool,
        copy_generation: Option<u64>,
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
                    .when_some(copy_generation, |el, generation| {
                        el.child(self.preview_copy_button(
                            "copy-inline-preview-text",
                            generation,
                            ButtonStyle::Ghost,
                            locale,
                            cx,
                        ))
                    })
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

    pub(super) fn preview_copy_button(
        &self,
        id: &'static str,
        generation: u64,
        style: ButtonStyle,
        locale: Language,
        cx: &Context<Self>,
    ) -> Button {
        let copied = self.copy_feedback.is_preview_text(generation);
        Button::new(
            id,
            locale.text(if copied {
                Text::Copied
            } else {
                Text::CopyContent
            }),
        )
        .icon(if copied { Icon::Check } else { Icon::Copy })
        .style(if copied {
            ButtonStyle::Tinted(Tone::Mint)
        } else {
            style
        })
        .compact()
        .on_press(cx.listener(|this, (), _, cx| {
            this.copy_active_preview_text(cx);
        }))
    }

    pub(super) fn preview_text_box(
        theme: Theme,
        id: impl Into<ElementId>,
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

    pub(super) fn preview_error_card(
        theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        reason: &PreviewFailureReason,
        origin: PreviewOrigin,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let session_id = session.session_id.clone();
        let retry_entry = entry.clone();
        let show_download_hint = reason.allows_original_download();
        let show_retry = reason.allows_retry();
        let show_hide = origin.is_inline() && reason.allows_inline_dismiss();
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
            .when(show_download_hint, |col| {
                col.child(
                    theme
                        .caption(locale.text(Text::PreviewDownloadFallbackHint))
                        .text_center(),
                )
            })
            .when(show_retry || show_hide, |col| {
                col.child(
                    row()
                        .gap(px(8.))
                        .pt(px(4.))
                        .when(show_retry, |el| {
                            el.child(
                                Button::new("retry-receive-preview", locale.text(Text::Retry))
                                    .icon(Icon::Refresh)
                                    .style(ButtonStyle::Secondary)
                                    .compact()
                                    .on_press(cx.listener(move |this, (), window, cx| {
                                        this.start_receive_preview(
                                            session_id.clone(),
                                            &retry_entry,
                                            ReceivePreviewMode::Manual,
                                            origin,
                                            window,
                                            cx,
                                        );
                                        cx.notify();
                                    })),
                            )
                        })
                        .when(show_hide, |el| {
                            el.child(
                                Button::new(
                                    "dismiss-inline-preview",
                                    locale.text(Text::HidePreview),
                                )
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .on_press(cx.listener(
                                    |this, (), window, cx| {
                                        this.hide_receive_preview(window, cx);
                                    },
                                )),
                            )
                        }),
                )
            })
    }
}
